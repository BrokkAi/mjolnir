// Port of brokk-sessionwiki 0.34.30 src/tool_summary.rs.
//
// Shared compact rendering and pairing for structured tool calls and results.

package brokksessionwiki

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

const primaryArgMax = 120

// IsCompactSummaryMessage recognizes compact lines after they have been
// reloaded from the text-only index, where the in-memory ToolSummary is
// intentionally not persisted.
func IsCompactSummaryMessage(message *Message) bool {
	return message.Role == RoleTool && IsCompactSummaryLine(message.Text)
}

// IsCompactSummaryLine is whether text is one compact summary line.
func IsCompactSummaryLine(text string) bool {
	return strings.HasPrefix(text, "→ ") && strings.Contains(text, " ⇒ ") && !strings.Contains(text, "\n")
}

// toolPartCall is the call of a message that carries one.
func toolPartCall(message *Message) (ToolCall, bool) {
	event, ok := message.Tool.(*ToolEventPart)
	if !ok {
		return ToolCall{}, false
	}
	call, ok := event.Part.(ToolPartCall)
	return call.Call, ok
}

// toolPartResult is the result of a message that carries one.
func toolPartResult(message *Message) (ToolResult, bool) {
	event, ok := message.Tool.(*ToolEventPart)
	if !ok {
		return ToolResult{}, false
	}
	result, ok := event.Part.(ToolPartResult)
	return result.Result, ok
}

type timedResult struct {
	result ToolResult
	ts     *time.Time
}

// FoldToolParts folds adapter-emitted tool parts into one compact,
// searchable Tool message. Already-folded summaries and legacy plain-text
// Tool messages pass through.
func FoldToolParts(session *Session) {
	count := len(session.Messages)
	callsByID := map[string][]int{}
	for index := range session.Messages {
		if call, ok := toolPartCall(&session.Messages[index]); ok {
			if call.ID != nil && *call.ID != "" {
				callsByID[*call.ID] = append(callsByID[*call.ID], index)
			}
		}
	}

	// callResults[i] is the message index of the result paired with call i,
	// resultCalls[j] the call index paired with result j; -1 is none.
	callResults := make([]int, count)
	resultCalls := make([]int, count)
	for i := range callResults {
		callResults[i] = -1
		resultCalls[i] = -1
	}
	for resultIndex := range session.Messages {
		result, ok := toolPartResult(&session.Messages[resultIndex])
		if !ok {
			continue
		}
		if result.CallID == nil || *result.CallID == "" {
			continue
		}
		queue, ok := callsByID[*result.CallID]
		if !ok {
			continue
		}
		for len(queue) > 0 {
			callIndex := queue[0]
			queue = queue[1:]
			if callResults[callIndex] < 0 {
				callResults[callIndex] = resultIndex
				resultCalls[resultIndex] = callIndex
				break
			}
		}
		callsByID[*result.CallID] = queue
	}

	var precedingCalls []int
	for index := range session.Messages {
		message := &session.Messages[index]
		if _, ok := toolPartCall(message); ok {
			if callResults[index] < 0 {
				precedingCalls = append(precedingCalls, index)
			}
			continue
		}
		if result, ok := toolPartResult(message); ok &&
			resultCalls[index] < 0 && (result.CallID == nil || *result.CallID == "") {
			for len(precedingCalls) > 0 {
				callIndex := precedingCalls[len(precedingCalls)-1]
				precedingCalls = precedingCalls[:len(precedingCalls)-1]
				if callResults[callIndex] < 0 {
					callResults[callIndex] = index
					resultCalls[index] = callIndex
					break
				}
			}
		}
	}

	resultValues := make([]*timedResult, count)
	for index := range session.Messages {
		if result, ok := toolPartResult(&session.Messages[index]); ok {
			resultValues[index] = &timedResult{result: result, ts: session.Messages[index].Ts}
		}
	}
	oldMessages := session.Messages
	folded := make([]Message, 0, len(oldMessages))
	for index, message := range oldMessages {
		if call, ok := toolPartCall(&message); ok {
			var result *timedResult
			if callResults[index] >= 0 {
				result = resultValues[callResults[index]]
			}
			summary := summaryForCall(call, message.Ts, result)
			message.Text = RenderSummary(&summary)
			message.Tool = &ToolEventSummary{Summary: summary}
			folded = append(folded, message)
			continue
		}
		if result, ok := toolPartResult(&message); ok {
			if resultCalls[index] >= 0 {
				continue
			}
			summary := summaryForOrphan(result)
			message.Text = RenderSummary(&summary)
			message.Tool = &ToolEventSummary{Summary: summary}
			folded = append(folded, message)
			continue
		}
		folded = append(folded, message)
	}
	session.Messages = folded
}

func summaryForCall(call ToolCall, started *time.Time, result *timedResult) ToolSummary {
	if call.withholdPayload {
		call.Args = jsonvalue.Object{}
	}
	summary := ToolSummary{Name: call.Name, ActionToolName: call.Name, Args: call.Args}
	if call.ID != nil {
		summary.StableID = *call.ID
	}
	if started != nil {
		ms := started.UnixMilli()
		summary.StartedAtMs = &ms
	}
	if tool, _, ok := core.ParseMjolnirMCPToolTitle(call.Name); ok && core.IsProtectedMjolnirMCPServer(tool.Server) {
		summary.CommandPreview = core.MjolnirSummaryArg(tool, core.RedactJSONValue(call.Args), "")
	} else if core.IsProtectedMjolnirMCPToolName(call.Name) {
		summary.CommandPreview = ""
	} else {
		summary.CommandPreview = primaryArg(call.Name, call.Args)
	}
	if result == nil {
		if call.reportedFailure {
			failed := true
			summary.IsError = &failed
		}
		return summary
	}
	lines := lineCount(result.result.Text)
	output := result.result.Text
	if call.withholdPayload {
		output = ""
	}
	isError := result.result.IsError || call.reportedFailure
	summary.Output = &output
	summary.IsError = &isError
	summary.Lines = &lines
	summary.ExitCode = result.result.ExitCode
	summary.Signal = result.result.Signal
	switch {
	case result.result.DurationMs != nil && *result.result.DurationMs >= 0:
		duration := *result.result.DurationMs
		summary.DurationMs = &duration
	case started != nil && result.ts != nil && !result.ts.Before(*started):
		duration := result.ts.Sub(*started).Milliseconds()
		summary.DurationMs = &duration
	}
	return summary
}

func summaryForOrphan(result ToolResult) ToolSummary {
	lines := lineCount(result.Text)
	output := result.Text
	isError := result.IsError
	summary := ToolSummary{
		Name: "tool", ActionToolName: "tool", Args: jsonvalue.Object{}, Output: &output,
		IsError: &isError, Lines: &lines, ExitCode: result.ExitCode, Signal: result.Signal,
	}
	if result.DurationMs != nil && *result.DurationMs >= 0 {
		summary.DurationMs = result.DurationMs
	}
	return summary
}

func lineCount(text string) int {
	return len(strLines(text))
}

// RenderSummary renders one structured summary in the shared compact format.
func RenderSummary(summary *ToolSummary) string {
	name := oneLine(summary.Name, primaryArgMax)
	arg := primaryArg(summary.Name, summary.Args)
	if arg == "" {
		arg = renderArgFallback(summary.Args)
	}
	if tool, ok := mjolnirSummaryTool(summary.Name); ok {
		name = tool.Server + "." + tool.Tool
		arg = mjolnirToolArg(tool, summary)
	}
	head := fmt.Sprintf("→ %s(%s)", name, arg)
	if summary.IsError == nil {
		return head + " ⇒ pending"
	}
	var lines int
	switch {
	case summary.Lines != nil:
		lines = *summary.Lines
	case summary.Output != nil:
		lines = lineCount(*summary.Output)
	}
	unit := "lines"
	if lines == 1 {
		unit = "line"
	}
	count := fmt.Sprintf("%d %s", lines, unit)
	if !*summary.IsError {
		return fmt.Sprintf("%s ⇒ ok · %s", head, count)
	}
	first := summary.failureSnippet()
	if first == "" {
		return fmt.Sprintf("%s ⇒ error · %s", head, count)
	}
	return fmt.Sprintf("%s ⇒ error · %s — %s", head, count, first)
}

func (summary *ToolSummary) protected() bool {
	return core.IsProtectedMjolnirMCPToolName(summary.Name) || core.IsProtectedMjolnirMCPToolName(summary.ActionToolName)
}

func (summary *ToolSummary) visibleOutput() *string {
	if summary.protected() {
		return nil
	}
	return summary.Output
}

// Native imports retain the output, while compacted calls carry just the snippet.
func (summary *ToolSummary) failureSnippet() string {
	if summary.IsError == nil || !*summary.IsError || summary.protected() {
		return ""
	}
	if summary.ErrorSnippet != nil {
		return core.RedactSecrets(*summary.ErrorSnippet)
	}
	if summary.Output != nil {
		snippet, _ := transcript.ToolErrorSnippet(*summary.Output)
		return snippet
	}
	return ""
}

// renderArgFallback preserves searchable prose in compact transcript summaries.
// Durable action previews use only primaryArg.
func renderArgFallback(args any) string {
	if jsonvalue.IsNull(args) {
		return "{}"
	}
	object, ok := jsObject(args)
	if ok {
		for _, key := range []string{"url", "query", "prompt", "description", "assignment", "note", "message", "op", "name", "id", "base"} {
			if value, found := object.Get(key); found {
				if text, valid := valueText(value); valid {
					return oneLine(core.RedactSecrets(text), primaryArgMax)
				}
			}
		}
	}
	encoded, err := jsonvalue.Marshal(core.RedactJSONValue(args))
	if err != nil {
		panic(fmt.Sprintf("encode tool arguments: %v", err))
	}
	return oneLine(string(encoded), primaryArgMax)
}

func primaryArg(name string, args any) string {
	name = toolNameAsciiLower(name)
	if name == "apply_patch" {
		if paths, ok := patchPaths(args); ok {
			return oneLine(core.RedactSecrets(paths), primaryArgMax)
		}
	}
	object, ok := jsObject(args)
	if !ok {
		return ""
	}
	if name == "grep" || name == "glob" {
		var pattern, path string
		if value, ok := object.Get("pattern"); ok {
			pattern, _ = valueText(value)
		}
		for _, key := range []string{"path", "paths", "include"} {
			if value, ok := object.Get(key); ok {
				if path, ok = valueText(value); ok {
					break
				}
			}
		}
		if pattern != "" && path != "" {
			return oneLine(core.RedactSecrets(pattern+" @ "+path), primaryArgMax)
		}
		if pattern != "" {
			return oneLine(core.RedactSecrets(pattern), primaryArgMax)
		}
		return oneLine(core.RedactSecrets(path), primaryArgMax)
	}
	keys := []string{"path", "file_path", "filePath", "filepath", "command", "cmd", "pattern"}
	shell := name == "shell" || name == "exec_command" || name == "bash"
	if shell {
		keys = []string{"command", "cmd", "path", "file_path", "filePath", "filepath", "pattern"}
	}
	for _, key := range keys {
		if value, ok := object.Get(key); ok {
			sep := ", "
			command := key == "command" || key == "cmd"
			if shell && command {
				sep = " "
			}
			if text, ok := valueTextWithSep(value, sep, command); ok {
				return oneLine(core.RedactSecrets(text), primaryArgMax)
			}
		}
	}
	return ""
}

// toolNameAsciiLower is str::to_ascii_lowercase.
func toolNameAsciiLower(text string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, text)
}

func valueText(value any) (string, bool) {
	return valueTextWithSep(value, ", ", false)
}

func valueTextWithSep(value any, separator string, command bool) (string, bool) {
	if text, ok := value.(string); ok {
		if strings.TrimSpace(text) == "" {
			return "", false
		}
		return text, true
	}
	values, ok := jsArray(value)
	if !ok || len(values) == 0 {
		return "", false
	}
	parts := make([]string, len(values))
	for i, item := range values {
		text, ok := item.(string)
		if !ok {
			return "", false
		}
		parts[i] = text
	}
	if command {
		parts = core.RedactCommandArgs(parts)
	}
	joined := strings.Join(parts, separator)
	if strings.TrimSpace(joined) == "" {
		return "", false
	}
	return joined, true
}

func patchPaths(args any) (string, bool) {
	var patch string
	found := false
	if text, ok := args.(string); ok {
		patch, found = text, true
	} else {
		for _, key := range []string{"patch", "input", "body", "diff"} {
			if text, ok := jsStr(jsIndex(args, key)); ok {
				patch, found = text, true
				break
			}
		}
		if !found {
			if object, ok := jsObject(args); ok {
				for _, member := range object {
					if text, ok := member.Value.(string); ok && strings.Contains(text, "*** ") {
						patch, found = text, true
						break
					}
				}
			}
		}
	}
	if !found {
		return "", false
	}
	var paths []string
	for _, line := range strLines(patch) {
		for _, prefix := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: "} {
			if rest, ok := strings.CutPrefix(line, prefix); ok {
				paths = append(paths, rest)
				break
			}
		}
	}
	if len(paths) == 0 {
		return "", false
	}
	return strings.Join(paths, ", "), true
}

// oneLine is transcript.OneLine: collapsing and capping share one
// owner with the error snippet.
func oneLine(text string, limit int) string {
	return transcript.OneLine(text, limit)
}

// RenderOutput returns non-empty tool output inside an adaptive Markdown
// fence, capped by raw-output bytes and lines. No output returns false, so
// readers can omit an empty expansion entirely.
func RenderOutput(summary *ToolSummary, maxBytes, maxLines int) (string, bool) {
	output := summary.visibleOutput()
	if output == nil || *output == "" {
		return "", false
	}
	body := capLines(*output, max(maxLines, 1))
	body = capBytes(body, maxBytes)
	if body == "" {
		return "", false
	}
	longest := longestBacktickRun(body)
	fence := strings.Repeat("`", max(3, longest+1))
	return fence + "text\n" + body + "\n" + fence, true
}

func capLines(text string, maxLines int) string {
	lines := strings.Split(text, "\n")
	if len(lines) <= maxLines {
		return text
	}
	if maxLines == 1 {
		return lines[0] + "…"
	}
	kept := maxLines - 1
	head := (kept + 1) / 2
	tail := kept - head
	omitted := len(lines) - head - tail
	rendered := strings.Join(lines[:head], "\n")
	rendered += fmt.Sprintf("\n[… %d lines omitted …]", omitted)
	if tail > 0 {
		rendered += "\n" + strings.Join(lines[len(lines)-tail:], "\n")
	}
	return rendered
}

func capBytes(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	if maxBytes == 0 {
		return ""
	}
	const marker = "… output bytes omitted …"
	if maxBytes <= len(marker) {
		return text[:floorCharBoundary(text, maxBytes)]
	}
	contentBudget := maxBytes - len(marker)
	headBudget := (contentBudget + 1) / 2
	tailBudget := contentBudget - headBudget
	headEnd := floorCharBoundary(text, headBudget)
	tailStart := ceilCharBoundary(text, max(len(text)-tailBudget, 0))
	return text[:headEnd] + marker + text[tailStart:]
}

// isCharBoundary is str::is_char_boundary.
func isCharBoundary(text string, index int) bool {
	return index == 0 || index == len(text) || (index < len(text) && utf8.RuneStart(text[index]))
}

func floorCharBoundary(text string, index int) int {
	index = min(index, len(text))
	for !isCharBoundary(text, index) {
		index--
	}
	return index
}

func ceilCharBoundary(text string, index int) int {
	index = min(index, len(text))
	for !isCharBoundary(text, index) {
		index++
	}
	return index
}

func longestBacktickRun(text string) int {
	longest, current := 0, 0
	for _, ch := range text {
		if ch == '`' {
			current++
			longest = max(longest, current)
		} else {
			current = 0
		}
	}
	return longest
}
