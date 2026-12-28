// Port of brokk-sessionwiki 0.34.30 src/tool_summary.rs.
//
// Shared compact rendering and pairing for structured tool calls and results.

package nativeparser

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"
	acp "github.com/BrokkAi/acp-go/schema/unstable"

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

	resultValues := make([]*ToolResult, count)
	for index := range session.Messages {
		if result, ok := toolPartResult(&session.Messages[index]); ok {
			resultValues[index] = &result
		}
	}
	oldMessages := session.Messages
	folded := make([]Message, 0, len(oldMessages))
	for index, message := range oldMessages {
		if call, ok := toolPartCall(&message); ok {
			var result *ToolResult
			if callResults[index] >= 0 {
				result = resultValues[callResults[index]]
			}
			summary := summaryForCall(call, result)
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

func summaryForCall(call ToolCall, result *ToolResult) ToolSummary {
	if result == nil {
		return ToolSummary{input: call.input, Name: call.Name, Args: call.Args}
	}
	lines := lineCount(result.Text)
	output := result.Text
	isError := result.IsError
	return ToolSummary{resultID: result.CallID, input: call.input, retainOutput: result.retainOutput, Name: call.Name, Args: call.Args, Output: &output, IsError: &isError, Lines: &lines}
}

func summaryForOrphan(result ToolResult) ToolSummary {
	name := "tool"
	if result.retainOutput {
		// Adoption omits anonymous "tool" placeholders. This result carries
		// its own content even when the call is outside the history window.
		name = "custom_tool_call_output"
	}
	return summaryForCall(ToolCall{Name: name, Args: jsonvalue.Object{}}, &result)
}

func lineCount(text string) int {
	return len(strLines(text))
}

// RenderSummary renders one structured summary in the shared compact format.
func RenderSummary(summary *ToolSummary) string {
	name := oneLine(summary.Name, primaryArgMax)
	arg := primaryArg(summary.Name, summary.Args)
	protected := core.IsProtectedMjolnirMCPToolName(summary.Name)
	if protected {
		name, arg = "unknown", ""
	}
	if tool, ok := mjolnirSummaryTool(summary.Name); ok {
		name = tool.CanonicalTitle()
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
	first := ""
	switch {
	case protected:
	case summary.ErrorSnippet != nil:
		first = *summary.ErrorSnippet
	case summary.Output != nil:
		if snippet, ok := transcript.ToolErrorSnippet(*summary.Output); ok {
			first = snippet
		}
	}
	if first == "" {
		return fmt.Sprintf("%s ⇒ error · %s", head, count)
	}
	return fmt.Sprintf("%s ⇒ error · %s — %s", head, count, first)
}

func primaryArg(name string, args any) string {
	object, ok := jsObject(args)
	if !ok {
		if jsonvalue.IsNull(args) {
			return "{}"
		}
		return oneLine(valueString(args), primaryArgMax)
	}
	if len(object) == 0 {
		return "{}"
	}

	normalizedName := toolNameAsciiLower(name)
	if normalizedName == "grep" || normalizedName == "glob" {
		var pattern, path *string
		if value, ok := object.Get("pattern"); ok {
			if text, ok := valueText(value); ok {
				pattern = &text
			}
		}
		for _, key := range []string{"path", "paths", "include"} {
			if value, ok := object.Get(key); ok {
				if text, ok := valueText(value); ok {
					path = &text
					break
				}
			}
		}
		switch {
		case pattern != nil && path != nil:
			return oneLine(*pattern+" @ "+*path, primaryArgMax)
		case pattern != nil:
			return oneLine(*pattern, primaryArgMax)
		case path != nil:
			return oneLine(*path, primaryArgMax)
		}
		return primaryArgFallback(object, args)
	}

	if normalizedName == "apply_patch" {
		if paths, ok := patchPaths(args); ok {
			return oneLine(paths, primaryArgMax)
		}
	}

	if normalizedName == "shell" || normalizedName == "exec_command" || normalizedName == "bash" {
		for _, key := range []string{"command", "cmd"} {
			if value, ok := object.Get(key); ok {
				if command, ok := valueTextWithSep(value, " "); ok {
					return oneLine(command, primaryArgMax)
				}
			}
		}
	}

	for _, key := range []string{
		"path",
		"file_path",
		"filePath",
		"filepath",
		"command",
		"cmd",
		"pattern",
		"url",
		"query",
		"prompt",
		"description",
		"assignment",
		"note",
		"message",
		"op",
		"name",
		"id",
	} {
		if value, ok := object.Get(key); ok {
			if text, ok := valueText(value); ok {
				return oneLine(text, primaryArgMax)
			}
		}
	}
	return primaryArgFallback(object, args)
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

// valueString is `Value::to_string`: the compact JSON text.
func valueString(value any) string {
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		// Every Value the adapters build encodes; Display cannot fail in
		// Rust.
		panic(fmt.Sprintf("encode tool arguments: %v", err))
	}
	return string(encoded)
}

func primaryArgFallback(object jsonvalue.Object, args any) string {
	for _, member := range object {
		if text, ok := member.Value.(string); ok {
			if strings.TrimSpace(text) != "" {
				return oneLine(text, primaryArgMax)
			}
			// find_map returns the first string; a blank one ends the search.
			break
		}
	}
	return oneLine(valueString(args), primaryArgMax)
}

func valueText(value any) (string, bool) {
	return valueTextWithSep(value, ", ")
}

func valueTextWithSep(value any, separator string) (string, bool) {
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
	if summary.Output == nil || *summary.Output == "" {
		return "", false
	}
	body := capLines(*summary.Output, max(maxLines, 1))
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

type historyInput struct {
	title        string
	protected    bool
	presentation core.ToolCallPresentation
}

func prepareInput(label string, args []byte) *historyInput {
	call := acp.ToolCall{Title: label, RawInput: args}
	tool, protected := transcript.ResolveMjolnirMCPCall(&call)
	p := core.DefaultToolCallPresentation()
	var name, title string
	if protected {
		name = tool.Tool
		title = tool.CanonicalTitle()
		p = transcript.ToolCallPresentation(&call)
		p.Source = core.PackedText{}
	} else {
		name, _ = transcript.HistoryToolName(&call)
		title = name
		p.Summary = name
	}
	p.DetailTrimmed = true
	if strings.HasPrefix(name, "spawn_") {
		p.RetainedParams = core.HistorySpawnParams(args)
	} else if !protected {
		p.CommandPreview = transcript.ToolCommandPreview(&call)
	}
	return &historyInput{title, protected, p}
}

// CompactNativeTool is shared by polling and adoption. Native calls are
// historical, so they cannot become pending work on the resumed worker.
// A nil OutputIsError records that no result was observed.
func (summary *ToolSummary) CompactNativeTool(index int) (core.TranscriptBodyTool, error) {
	call, p, err := summary.compactCall(schema.ToolCallId(fmt.Sprintf("import-%d", index)))
	if err != nil {
		return core.TranscriptBodyTool{}, err
	}
	raw, err := json.Marshal(call)
	if err != nil {
		return core.TranscriptBodyTool{}, err
	}
	return core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(raw), Presentation: p}, nil
}

func (summary *ToolSummary) compactCall(id schema.ToolCallId) (schema.ToolCall, *core.ToolCallPresentation, error) {
	input := summary.input
	if input == nil {
		args, err := jsonvalue.Marshal(summary.Args)
		if err != nil {
			return schema.ToolCall{}, nil, err
		}
		input = prepareInput(summary.Name, args)
	}
	p := input.presentation
	p.OutputIsError = summary.IsError
	status := schema.ToolCallStatusCompleted
	if summary.IsError != nil && *summary.IsError {
		status = schema.ToolCallStatusFailed
		if !input.protected && summary.Output != nil {
			if snippet, ok := transcript.ToolErrorSnippet(*summary.Output); ok {
				p.ErrorSnippet = &snippet
			}
		}
	}
	call := schema.ToolCall{ToolCallID: id, Title: input.title, Status: &status}
	// A live edit may already own a diff in content. Use ACP's rawOutput
	// for the bounded, redacted result in both adoption and live updates.
	if summary.retainOutput && !input.protected && summary.Output != nil {
		raw, err := json.Marshal(map[string]string{"type": "custom_tool_call_output", "output": *summary.Output})
		if err != nil {
			return schema.ToolCall{}, nil, err
		}
		call.RawOutput = raw
	}
	return call, &p, nil
}
