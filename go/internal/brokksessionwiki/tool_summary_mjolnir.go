package brokksessionwiki

import (
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// mjolnirSummaryTool recognizes the Mjolnir MCP names whose compact text has
// always used the allowlist renderer. Other servers keep generic rendering.
func mjolnirSummaryTool(name string) (core.MjolnirMCPTool, bool) {
	if tool, _, ok := core.ParseMjolnirMCPToolTitle(name); ok &&
		(tool.Server == core.SubagentMCPServer || tool.Server == core.ReviewMCPServer) {
		return tool, true
	}
	return core.MjolnirMCPTool{}, false
}

// mjolnirQualifiedToolName preserves the server Codex records separately from
// the tool, including namespace, invocation and history-item spellings.
func mjolnirQualifiedToolName(server, tool string) string {
	for _, candidate := range []string{server, strings.TrimPrefix(server, "mcp__")} {
		if parsed, ok := core.ParseMjolnirMCPTool(candidate + "." + tool); ok && core.IsProtectedMjolnirMCPServer(parsed.Server) {
			return parsed.Server + "." + parsed.Tool
		}
	}
	return tool
}

func MjolnirToolHasSummaryFields(tool core.MjolnirMCPTool) bool {
	return core.MjolnirToolHasSummaryFields(tool)
}

func MjolnirSummaryArgs(tool core.MjolnirMCPTool, input any) jsonvalue.Object {
	return core.MjolnirSummaryArgs(tool, input)
}

func mjolnirToolArg(tool core.MjolnirMCPTool, summary *ToolSummary) string {
	outcome := ""
	if tool.Server == core.SubagentMCPServer && tool.Tool == "send_message" {
		outcome, _ = sendMessageOutcome(summary)
	}
	return core.MjolnirSummaryArg(tool, core.RedactJSONValue(summary.Args), outcome)
}

// sendMessageOutcome is "<status> via <via>" from a successful send_message
// result: the Outcome already extracted by the indexer when set, else parsed
// from Output (the native adapters' path).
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

// SendMessageOutcomeText extracts a one-token delivery status and route from
// the JSON envelopes Mjolnir's send_message answer can arrive in.
func SendMessageOutcomeText(output string) (string, bool) {
	result, ok := jsParse(strings.TrimSpace(output))
	if !ok {
		return "", false
	}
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

func identifierText(value any) (string, bool) {
	text, ok := value.(string)
	if !ok || text == "" || strings.ContainsFunc(text, func(r rune) bool { return r <= ' ' }) {
		return "", false
	}
	return text, true
}
