// Port of mj-transcript/src/transcript.rs.
//
// Transcript projection and presentation implementation.
//
// The Rust module re-exports all of mj_core::transcript (`pub use
// mj_core::transcript::*`). Go has no re-exports: callers use package core
// for those items (core.ChatEntry, core.ToolStatus, core.SanitizeTerminalText,
// core.HarnessTurnItemPrefix, ...).
//
// ACP types come from acp-go's unstable schema, as in core's transcript.go:
// core.OpaqueToolCall.Decode returns an unstable acp.ToolCall and
// core.ToolCallPresentation holds an unstable acp.ToolKind.

package transcript

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"
	acp "github.com/BrokkAi/acp-go/schema/unstable"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const toolSummarySourceBytes = 64 * 1024
const toolSummaryMaxNesting = 16

// unnamedCommandSummary stands for a command whose name is an expansion,
// such as `$E cargo test`.
const unnamedCommandSummary = "…"

// ToolSummaryVersion is the parser-rule version stored with cached tool
// summaries.
const ToolSummaryVersion uint8 = 22

const errorLineBytes = 256
const editSnippetBytes = 512

// truncateUTF8 is text cut to at most maxBytes at a character boundary
// (Rust's floor_char_boundary).
func truncateUTF8(text string, maxBytes int) string {
	if maxBytes >= len(text) {
		return text
	}
	for maxBytes > 0 && !utf8.RuneStart(text[maxBytes]) {
		maxBytes--
	}
	return text[:maxBytes]
}

// OneLine collapses every whitespace run to one space and caps the
// result at limit runes, ending with … when cut (the cap includes the
// ellipsis).
func OneLine(text string, limit int) string {
	flat := strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(flat) <= limit {
		return flat
	}
	keep := max(limit-1, 0)
	return string([]rune(flat)[:keep]) + "…"
}

// ToolErrorSnippet caps, measured on 318 failing mcp_mj-* calls in 23
// Antigravity transcripts: whitespace-collapsed message||error text had
// p50=160, p90=739, p95=1,069, p99=1,393 (one 21,706-rune outlier), so
// its cap is p99*1.5 ~= 2,100; a JSON value without a usable
// message/error had p99=1,544, so its cap is 2,320. Unstructured output
// keeps the old 120-rune first-line cap so large stderr does not bloat
// the index.
const (
	toolErrorMessageMaxRunes = 2100
	toolErrorJSONMaxRunes    = 2320
	// ToolErrorLineMaxRunes is the first-line cap for unstructured
	// output, shared with older builds' rendering of a stored legacy
	// first error line.
	ToolErrorLineMaxRunes = 120
)

// Sanitize a freshly parsed diagnostic before JSON encoding can hide
// terminal controls inside escapes.
func sanitizeJSONValueStrings(value any) any {
	var walk func(*any)
	walk = func(node *any) {
		switch v := (*node).(type) {
		case string:
			*node = core.SanitizeTerminalText(v)
		case []any:
			for i := range v {
				walk(&v[i])
			}
		case jsonvalue.Object:
			for i := range v {
				v[i].Key = core.SanitizeTerminalText(v[i].Key)
				walk(&v[i].Value)
			}
		}
	}
	walk(&value)
	return value
}

// Only escaped backslashes in a clipped string are inert for terminal
// sanitization and secret redaction. Other escapes can hide controls,
// word boundaries, whitespace, slashes or quotes around arguments.
func unsafeJSONTail(tail string) bool {
	for i := 0; i+1 < len(tail); i++ {
		if tail[i] == '\\' {
			i++
			if tail[i] != '\\' {
				return true
			}
		}
	}
	return false
}

// unsafeHistoryJSON scans every JSON token in trimmed, including nested and
// repeated object members. When clipped is true, it checks truncated
// diagnostics without treating ordinary bracketed log prefixes or quoted paths
// as incomplete JSON; when clipped is false, trimmed is expected to be complete
// JSON and any unexpected decode error is treated as unsafe.
func unsafeHistoryJSON(trimmed string, clipped bool) bool {
	candidate := trimmed
	if clipped {
		candidate = strings.TrimSuffix(trimmed, "…")
	}
	dec := json.NewDecoder(strings.NewReader(candidate))
	dec.UseNumber()
	var stack []json.Delim
	var expectKey, credentialValue bool
	var lastSafeOffset int64
	for {
		token, err := dec.Token()
		if err != nil {
			if !clipped {
				return err != io.EOF || len(stack) != 0
			}
			if err != io.ErrUnexpectedEOF && !(err == io.EOF && len(stack) != 0) {
				return false
			}
			tail := candidate[lastSafeOffset:]
			if credentialValue {
				// The preview can end anywhere inside the quoted replacement.
				const whitespace = " \t\r\n"
				value := strings.TrimLeft(tail, whitespace)
				value = strings.TrimLeft(strings.TrimPrefix(value, ":"), whitespace)
				if !strings.HasPrefix(`"`+credentialMarker+`"`, value) {
					return true
				}
			}
			return unsafeJSONTail(tail)
		}
		lastSafeOffset = dec.InputOffset()
		if credentialValue && token != credentialMarker {
			return true
		}
		credentialValue = false
		switch v := token.(type) {
		case string:
			// A retained line can start at a member of a pretty-printed
			// object. Give the decoder object context for the value.
			if clipped && len(stack) == 0 && candidate[0] == '"' && strings.HasPrefix(strings.TrimSpace(candidate[lastSafeOffset:]), ":") {
				return unsafeHistoryJSON("{"+candidate, true)
			}
			if core.SanitizeTerminalText(v) != v || core.RedactHistorySecrets(v) != v {
				return true
			}
			if expectKey {
				credentialValue = core.IsHistoryCredentialField(v)
				expectKey = false
				continue
			}
		case json.Delim:
			switch v {
			case '{', '[':
				stack = append(stack, v)
			case '}', ']':
				stack = stack[:len(stack)-1]
			}
		}
		expectKey = len(stack) > 0 && stack[len(stack)-1] == '{'
	}
}

// unsafeTruncatedJSON checks a clipped diagnostic without treating ordinary
// bracketed log prefixes or quoted paths as incomplete JSON.
func unsafeTruncatedJSON(trimmed string) bool {
	return unsafeHistoryJSON(trimmed, true)
}

// RedactToolJSON preserves sanitized JSON text byte-for-byte when every token
// in it (including any earlier repeated object members) is already clean;
// otherwise it re-encodes parsed through core.RedactHistoryJSONValue.
func RedactToolJSON(text string, parsed any) string {
	if !unsafeHistoryJSON(strings.TrimSpace(text), false) {
		return text
	}
	return string(mustMarshalJSONValue(core.RedactHistoryJSONValue(parsed)))
}

// safeToolDiagnostic protects both new and already clipped diagnostics.
// Pass a freshly parsed value when available. Only re-encode unsafe JSON.
func safeToolDiagnostic(text string, parsed any) string {
	text = core.SanitizeTerminalText(text)
	if parsed == nil {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" || strings.IndexByte(`[{"`, trimmed[0]) < 0 {
			return core.RedactHistorySecrets(text)
		}
		var err error
		parsed, err = jsonvalue.Parse([]byte(trimmed))
		if err != nil && unsafeTruncatedJSON(trimmed) {
			return "[omitted]"
		}
	}
	if parsed != nil {
		text = RedactToolJSON(text, parsed)
	}
	return core.RedactHistorySecrets(text)
}

// ToolErrorSnippet is the one-line error text a failed tool's output
// contributes to a compact summary and to a trimmed tool presentation.
// A JSON envelope (an object with a non-blank string message, else
// error) unwraps to that string; any other JSON object or array keeps
// its whole collapsed text; unstructured output keeps its first
// non-blank line. false when the output has no non-blank text.
func ToolErrorSnippet(output string) (string, bool) {
	output = core.SanitizeTerminalText(output)
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return "", false
	}
	if value, err := jsonvalue.Parse([]byte(trimmed)); err == nil {
		switch value.(type) {
		case string:
			return OneLine(safeToolDiagnostic(trimmed, value), ToolErrorLineMaxRunes), true
		case jsonvalue.Object, []any:
			for _, key := range []string{"message", "error"} {
				text, ok := transcriptGetString(value, key)
				if !ok {
					continue
				}
				text = safeToolDiagnostic(text, nil)
				if strings.TrimSpace(text) != "" {
					return OneLine(text, toolErrorMessageMaxRunes), true
				}
			}
			return OneLine(safeToolDiagnostic(trimmed, value), toolErrorJSONMaxRunes), true
		}
	}
	for _, line := range rustLines(output) {
		trimmedLine := strings.TrimSpace(line)
		if trimmedLine == "" {
			continue
		}
		if strings.IndexByte(`[{"`, trimmedLine[0]) >= 0 {
			if parsed, err := jsonvalue.Parse([]byte(trimmedLine)); err == nil {
				return OneLine(safeToolDiagnostic(trimmedLine, parsed), ToolErrorLineMaxRunes), true
			}
			if unsafeTruncatedJSON(trimmedLine) {
				return "[omitted]", true
			}
		}
		// Plain text may carry a multi-line quoted credential value (such as
		// --password "alpha\nbeta"); redact the complete text before taking its
		// first non-blank line.
		for _, redactedLine := range rustLines(core.RedactHistorySecrets(output)) {
			if strings.TrimSpace(redactedLine) != "" {
				return OneLine(redactedLine, ToolErrorLineMaxRunes), true
			}
		}
		return "", false
	}
	return "", false
}

// Settlement and untrimmed rows written before ErrorSnippet use the same
// diagnostic. A provider's explicit error takes precedence over progress
// text or an exit status from a terminal.
func settledToolErrorSnippet(call *acp.ToolCall, terminals []core.TerminalOutputRecord, isError bool) *string {
	if !isError {
		return nil
	}
	if _, protected := HistoryToolName(call); protected {
		return nil
	}
	if diagnostic := ToolErrorDetail(call.RawOutput); diagnostic != nil && !core.VisibleTextBlank(*diagnostic) {
		return toolErrorSnippet(*diagnostic)
	}
	return toolErrorSnippet(ToolOutput(call, terminals))
}

func toolErrorSnippet(output string) *string {
	snippet, ok := ToolErrorSnippet(output)
	if !ok {
		return nil
	}
	return &snippet
}

// firstErrorLine is the first non-blank line of a failed tool's output,
// bounded to errorLineBytes; nil when the tool did not fail or printed
// nothing. Only a standalone terminal's trimmed row still uses it; a
// tool presentation holds its ErrorSnippet instead.
func firstErrorLine(output string, isError bool) *string {
	if !isError {
		return nil
	}
	for _, line := range rustLines(output) {
		if line = strings.TrimSpace(line); line != "" {
			line = truncateUTF8(line, errorLineBytes)
			return &line
		}
	}
	return nil
}

// ToolOutput is everything a tool call shows as its output: its content,
// terminal outputs and raw output, one detail per line.
func ToolOutput(call *acp.ToolCall, terminalOutputs []core.TerminalOutputRecord) string {
	details := ToolContentDetails(call.Content, terminalOutputs, call.RawOutput, core.ToolStatusOf(toolCallStatus(call)))
	return strings.Join(EnglishDetails(details), "\n")
}

// ToolOutcomeForTool combines the outcome in rawOutput with terminal results
// in their recorded order. RawOutput is decoded before outcome extraction.
func ToolOutcomeForTool(call *schema.ToolCall, terminals []core.TerminalOutputRecord) ToolOutcome {
	return toolOutcomeForRawOutput(call.RawOutput, terminals)
}

func toolOutcomeForRawOutput(raw json.RawMessage, terminals []core.TerminalOutputRecord) ToolOutcome {
	var rawOutput any
	if raw != nil {
		rawOutput, _ = jsonvalue.Parse(raw)
	}
	outcome := ToolOutcomeFromRawOutput(rawOutput)
	for i := range terminals {
		outcome.ObserveTerminal(terminals[i].ExitCode, terminals[i].Signal)
	}
	return outcome
}

// ToolOutputIsError reports whether a tool call failed, by its status, its
// raw output or any of its terminals.
func ToolOutputIsError(call *acp.ToolCall, terminalOutputs []core.TerminalOutputRecord) bool {
	outcome := toolOutcomeForRawOutput(call.RawOutput, terminalOutputs)
	return toolCallStatus(call) == acp.ToolCallStatusFailed || outcome.IsError()
}

// enrichSettledTool captures compact output and edit evidence after all
// parts of a tool event have been applied, including a terminal arriving
// after ACP settlement. body is a pointer to the interface so a Tool body,
// held by value, can be replaced; a stored presentation is copied before it
// changes, because other snapshots share it.
func enrichSettledToolAt(body *core.TranscriptBody, createdAtMs, settledAtMs int64) *acp.ToolCall {
	tool, ok := (*body).(core.TranscriptBodyTool)
	if !ok {
		return nil
	}
	switch tool.Call.TypedStatus() {
	case acp.ToolCallStatusCompleted, acp.ToolCallStatusFailed:
	default:
		return nil
	}
	if tool.Presentation != nil && tool.Presentation.DetailTrimmed {
		return nil
	}
	call, err := tool.Call.Decode()
	if err != nil {
		slog.Warn("could not enrich a stored tool call", "error", err)
		return nil
	}
	presentation := MaterializedToolCallPresentation(tool.Presentation, &call)
	output := ToolOutput(&call, tool.TerminalOutputs)
	outcome := toolOutcomeForRawOutput(call.RawOutput, tool.TerminalOutputs)
	isError := toolCallStatus(&call) == acp.ToolCallStatusFailed || outcome.IsError()
	lineCount := uint64(len(rustLines(output)))
	presentation.OutputLineCount = &lineCount
	presentation.OutputIsError = &isError
	presentation.ErrorSnippet = settledToolErrorSnippet(&call, tool.TerminalOutputs, isError)
	presentation.FirstErrorLine = nil
	presentation.EditSnippets = nil
	presentation.ExitCode = outcome.ExitCode
	if outcome.Signal != nil {
		signal := truncateUTF8(*outcome.Signal, 64)
		presentation.Signal = &signal
	} else {
		presentation.Signal = nil
	}
	presentation.CommandPreview = boundedCommandPreview(&call, tool.Presentation)
	name, protected := HistoryToolName(&call)
	if !protected && presentation.ToolKind == acp.ToolKindExecute && strings.HasPrefix(presentation.Summary, "gh ") {
		// A late terminal can replace a provisional result or report failure.
		presentation.Summary = strings.TrimSuffix(presentation.Summary, presentation.GithubItemSuffix)
		presentation.GithubItemSuffix = ""
		if !isError {
			presentation.GithubItemSuffix = ghShellSuffix(presentation.Summary, &call, tool.TerminalOutputs)
			presentation.Summary += presentation.GithubItemSuffix
		}
	}
	if strings.HasPrefix(name, "spawn_") {
		if params := core.HistorySpawnParams(call.RawInput); params != nil {
			presentation.RetainedParams = params
		}
	} else {
		presentation.RetainedParams = nil
	}
	if presentation.DurationMs == nil && createdAtMs > 0 {
		duration := max(int64(0), settledAtMs-createdAtMs)
		presentation.DurationMs = &duration
	}
	if toolCallStatus(&call) == acp.ToolCallStatusCompleted {
		for i := range call.Content {
			diff := call.Content[i].Diff
			if call.Content[i].Kind != acp.ToolCallContentKindDiff || diff == nil {
				continue
			}
			path := strings.ReplaceAll(diff.Path, "\\", "/")
			patch := core.PatchOf(&schema.Diff{Path: diff.Path, OldText: diff.OldText, NewText: diff.NewText, Meta: diff.Meta})
			if path != "" && patch.Text != "" {
				kind := core.ToolEditKindEdit
				if patch.Created {
					kind = core.ToolEditKindWrite
				}
				presentation.EditSnippets = append(presentation.EditSnippets, core.ToolEditSnippet{
					Path:    path,
					Kind:    kind,
					Snippet: truncateUTF8(patch.Text, editSnippetBytes),
				})
			}
		}
	}
	presentation.Source = core.PackedText{}
	tool.Presentation = &presentation
	*body = tool
	return &call
}

// CompactToolCallForRetention keeps the visible tool summary and the
// identities needed to attach a late terminal result. The caller is
// responsible for persisting the full body.
//
// Returns whether anything changed, so a caller can skip the write. body is
// a pointer to the interface so a Tool body, held by value, can be replaced.
func CompactToolCallForRetention(body *core.TranscriptBody) bool {
	tool, ok := (*body).(core.TranscriptBodyTool)
	if !ok {
		return false
	}
	switch tool.Call.TypedStatus() {
	case acp.ToolCallStatusCompleted, acp.ToolCallStatusFailed:
	default:
		return false
	}
	if tool.Presentation != nil && tool.Presentation.DetailTrimmed {
		return false
	}
	// Refresh the recorded summary from the full output while it is
	// still here: a row settled by an older build holds the old first
	// line (often just "{"), and compaction is the last chance to
	// unwrap it. Historical last-change times do not imply a duration.
	call := enrichSettledToolAt(body, 0, 0)
	if call == nil {
		return false
	}
	identity, protected := ResolveMjolnirMCPCall(call)
	tool = (*body).(core.TranscriptBodyTool)
	if tool.Presentation == nil {
		return false
	}
	presentation := *tool.Presentation
	presentation.Source = core.PackedText{}
	presentation.DetailTrimmed = true
	if protected && identity.CanonicalTitle() == "mj-agents.send_message" && toolCallStatus(call) != acp.ToolCallStatusFailed {
		recipients := callMessageRecipients(call)
		if recipients.First[0].ID != "" || recipients.First[1].ID != "" {
			presentation.MessageRecipients = &recipients
		}
	}
	tool.Presentation = &presentation
	refs := slices.Clone(tool.TerminalRefs)
	ids := slices.Clone(tool.Call.TerminalIDs())
	for i := range tool.TerminalOutputs {
		ids = append(ids, tool.TerminalOutputs[i].TerminalID)
	}
	for _, id := range ids {
		if !slices.Contains(refs, id) {
			refs = append(refs, id)
		}
	}
	tool.TerminalRefs = refs
	tool.TerminalOutputs = nil
	tool.Call.Edit(func(value *any) {
		object, ok := (*value).(jsonvalue.Object)
		if !ok {
			return
		}
		if protected {
			object.Set("title", identity.CanonicalTitle())
			nameStr := stringValue(call.Name)
			if !core.IsProtectedMjolnirMCPToolName(call.Title) && !core.IsProtectedMjolnirMCPToolName(nameStr) {
				object.Set("name", identity.CanonicalTitle())
			} else if core.IsProtectedMjolnirMCPToolName(nameStr) {
				if nameTool, ok := resolveProtectedTitle(nameStr, ""); !ok || nameTool != identity {
					object.Set("name", identity.CanonicalTitle())
				}
			}
		}
		// serde_json's Map::remove under preserve_order is swap_remove.
		for _, field := range []string{"rawInput", "rawOutput", "_meta"} {
			object.SwapDelete(field)
		}
		*value = object
		member, ok := object.Get("content")
		if !ok {
			return
		}
		content, ok := member.([]any)
		if !ok {
			return
		}
		// Diffs stay, because the transcript still shows their stat. Their
		// patch text does not, and neither do the two file copies an older
		// record holds instead of a patch: core.DropPatchText turns those
		// into the counts formatDiffstat reads before dropping them.
		retained := make([]any, 0, len(content))
		for _, item := range content {
			if kind, ok := transcriptGetString(item, "type"); ok && kind == "diff" {
				retained = append(retained, item)
			}
		}
		for i := range retained {
			dropDiffBody(&retained[i])
		}
		object.Set("content", retained)
		*value = object
	})
	*body = tool
	return true
}

// CompactTranscriptBodyForRetention trims a settled row's detail to what
// its compact form still shows: a standalone terminal keeps its outcome,
// line count and first error line; a tool call is compacted by
// CompactToolCallForRetention. Returns whether anything changed.
func CompactTranscriptBodyForRetention(body *core.TranscriptBody) bool {
	if terminal, ok := (*body).(core.TranscriptBodyTerminalOutput); ok {
		if terminal.DetailTrimmed {
			return false
		}
		output := terminal.Record.Output.Text()
		lineCount := uint64(len(rustLines(output)))
		terminal.OutputLineCount = &lineCount
		terminal.FirstErrorLine = firstErrorLine(output,
			terminal.Record.Signal != nil || (terminal.Record.ExitCode != nil && *terminal.Record.ExitCode != 0))
		terminal.Record.Output = core.PackedText{}
		terminal.DetailTrimmed = true
		*body = terminal
		return true
	}
	return CompactToolCallForRetention(body)
}

// transcriptGetString is value.get(key).and_then(Value::as_str) on a
// jsonvalue value.
func transcriptGetString(value any, key string) (string, bool) {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return "", false
	}
	member, ok := object.Get(key)
	if !ok {
		return "", false
	}
	text, ok := member.(string)
	return text, ok
}

// dropDiffBody drops a diff's patch text in place. item is one element of a
// tool call's content array, as a jsonvalue value.
//
// Round-trip through ToolCallContent, not Diff: the variant tag lives on the
// enum, and writing back a bare Diff would strip it and make the whole tool
// call unreadable.
func dropDiffBody(item *any) {
	encoded, err := jsonvalue.Marshal(*item)
	if err != nil {
		slog.Warn("skipping unreadable tool content during retention", "error", err)
		return
	}
	var content schema.ToolCallContent
	if err := json.Unmarshal(encoded, &content); err != nil {
		// Content this cannot read is content it must not rewrite.
		slog.Warn("skipping unreadable tool content during retention", "error", err)
		return
	}
	if content.Diff == nil {
		return
	}
	if !core.DropPatchText(content.Diff) {
		return
	}
	rewritten, err := json.Marshal(content)
	if err == nil {
		var value any
		if value, err = jsonvalue.Parse(rewritten); err == nil {
			*item = value
			return
		}
	}
	slog.Warn("could not rewrite a diff during retention", "error", err)
}

// toolSummarySource holds the original invocation until a consumer selects
// the parts it needs. Only displaySource may discard arguments.
//
//sumtype:decl
type toolSummarySource interface {
	isToolSummarySource()
}

type toolSummarySourceShell struct {
	script string
}

type toolSummarySourceArgv struct {
	words        []string // executable followed by literal arguments
	separateArgs bool
}

func (toolSummarySourceShell) isToolSummarySource() {}
func (toolSummarySourceArgv) isToolSummarySource()  {}

// ToolCallUpdateChangesPresentation reports whether a partial update changes
// inputs used to derive the tool summary. acp-go's ToolCallUpdate carries
// the update fields inline (Rust's ToolCallUpdateFields).
func ToolCallUpdateChangesPresentation(call *acp.ToolCall, fields *acp.ToolCallUpdate) bool {
	kind := toolCallKind(call)
	if fields.RawOutput != nil || fields.Content != nil || fields.Status != nil {
		// A tool whose summary names what its result reports is rebuilt
		// when the result or its failed status changes.
		if callUsesMjolnirOutput(call) &&
			((fields.RawOutput != nil && !rawValuePresentAndEqual(fields.RawOutput, call.RawOutput)) ||
				(fields.Content != nil && !toolContentTextsEqual(call.Content, fields.Content)) ||
				(fields.Status != nil && (*fields.Status == acp.ToolCallStatusFailed) != (toolCallStatus(call) == acp.ToolCallStatusFailed))) {
			return true
		}
	}
	if kind != acp.ToolKindExecute &&
		((fields.Locations != nil && !slices.Equal(toolLocationPaths(call.Locations), toolLocationPaths(fields.Locations))) ||
			(fields.Content != nil && !slices.Equal(ToolDiffPaths(call.Content), ToolDiffPaths(fields.Content)))) {
		if _, protected := HistoryToolName(call); !protected {
			paths, searchLike := rawFilePaths(call.RawInput)
			if !searchLike && !slices.ContainsFunc(paths, func(path string) bool { _, ok := summaryFileName(path); return ok }) {
				return true
			}
		}
	}
	return (fields.Name != nil && stringValue(fields.Name) != stringValue(call.Name)) ||
		(fields.Title != nil && *fields.Title != call.Title) ||
		(fields.Kind != nil && *fields.Kind != kind) ||
		(fields.RawInput != nil && !rawValuePresentAndEqual(fields.RawInput, call.RawInput)) ||
		(kind == acp.ToolKindExecute &&
			fields.RawOutput != nil && !rawValuePresentAndEqual(fields.RawOutput, call.RawOutput) &&
			commandSource(call.RawInput) == nil)
}

// rawValuePresentAndEqual is Rust's `Some(value) == other`: other is
// present and the same JSON value, objects compared without regard to member
// order as serde_json compares them.
func rawValuePresentAndEqual(value, other json.RawMessage) bool {
	if other == nil {
		return false
	}
	left, err := jsonvalue.Parse(value)
	if err != nil {
		return false
	}
	right, err := jsonvalue.Parse(other)
	if err != nil {
		return false
	}
	return jsonValueEqual(left, right)
}

// jsonValueEqual is serde_json::Value equality on jsonvalue values: object
// members compare by key whatever their order, as Rust's Map does.
func jsonValueEqual(a, b any) bool {
	switch x := a.(type) {
	case jsonvalue.Object:
		y, ok := b.(jsonvalue.Object)
		if !ok || len(x) != len(y) {
			return false
		}
		for _, member := range x {
			other, ok := y.Get(member.Key)
			if !ok || !jsonValueEqual(member.Value, other) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !jsonValueEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	}
	switch b.(type) {
	case jsonvalue.Object, []any:
		return false
	}
	return jsonvalue.Equal(a, b)
}

// toolCallKind is the call's kind, ToolKind's default (other) when absent.
func toolCallKind(call *acp.ToolCall) acp.ToolKind {
	if call.Kind == nil {
		return acp.ToolKindOther
	}
	return *call.Kind
}

// toolCallStatus is the call's status, ToolCallStatus's default (pending)
// when absent.
func toolCallStatus(call *acp.ToolCall) acp.ToolCallStatus {
	if call.Status == nil {
		return acp.ToolCallStatusPending
	}
	return *call.Status
}

// UpdateToolCall applies a partial ACP update to a complete call: each field
// present in the update replaces the call's. It is the Rust ACP crate's
// ToolCall::update, which acp-go does not provide.
func UpdateToolCall(call *acp.ToolCall, fields *acp.ToolCallUpdate) {
	if fields.Title != nil {
		call.Title = *fields.Title
	}
	if fields.Name != nil {
		name := *fields.Name
		call.Name = &name
	}
	if fields.Kind != nil {
		kind := *fields.Kind
		call.Kind = &kind
	}
	if fields.Status != nil {
		status := *fields.Status
		call.Status = &status
	}
	if fields.Content != nil {
		call.Content = fields.Content
	}
	if fields.Locations != nil {
		call.Locations = fields.Locations
	}
	if fields.RawInput != nil {
		call.RawInput = fields.RawInput
	}
	if fields.RawOutput != nil {
		call.RawOutput = fields.RawOutput
	}
}

// ToolCallPresentation computes the stable presentation metadata for one
// complete ACP call.
func ToolCallPresentation(call *acp.ToolCall) core.ToolCallPresentation {
	kind := toolCallKind(call)
	if tool, protected := ResolveMjolnirMCPCall(call); protected {
		return mjToolPresentation(call, tool, nil, core.ToolUpdateState{})
	}
	if kind != acp.ToolKindExecute {
		return filePresentation(call.Title, kind, call.RawInput, toolLocationPaths(call.Locations), ToolDiffPaths(call.Content), nil)
	}
	if source, from := executeSource(call); source != nil {
		return presentationFromSource(source, from, kind, call.Title)
	}
	return presentationFromTitle(call.Title, kind)
}

func executeSource(call *acp.ToolCall) (toolSummarySource, core.ToolSummarySourceKind) {
	if source := commandSource(call.RawInput); source != nil {
		return source, core.ToolSummarySourceKindRawInput
	}
	return commandSource(call.RawOutput), core.ToolSummarySourceKindRawOutput
}

// MaterializedToolCallPresentation uses cached presentation data when it was
// produced by current parser rules, otherwise rebuilds it from the complete
// stored call. This lets parser fixes repair existing transcripts while
// current summaries remain cheap to load.
//
// Retention keeps the title but drops a finished call's raw input and output,
// so only title-derived summaries can be rebuilt after retention.
func MaterializedToolCallPresentation(stored *core.ToolCallPresentation, call *acp.ToolCall) core.ToolCallPresentation {
	return MaterializedToolCallPresentationWithTerminals(stored, call, nil)
}

// MaterializedToolCallPresentationWithTerminals uses already joined terminal
// records to repair stale labels whose result was only captured by ACP.
func MaterializedToolCallPresentationWithTerminals(stored *core.ToolCallPresentation, call *acp.ToolCall, terminals []core.TerminalOutputRecord) core.ToolCallPresentation {
	if stored == nil {
		return ToolCallPresentation(call)
	}
	keep := stored.SummaryVersion >= ToolSummaryVersion ||
		(stored.DetailTrimmed && stored.SourceKind != core.ToolSummarySourceKindTitle)
	switch stored.SourceKind {
	case core.ToolSummarySourceKindRawInput:
		keep = keep || call.RawInput == nil
	case core.ToolSummarySourceKindRawOutput:
		// A harness may deliver an Mjolnir tool's result as content only.
		keep = keep || (call.RawOutput == nil && (len(call.Content) == 0 || !callUsesMjolnirOutput(call)))
	case core.ToolSummarySourceKindTitle:
	}
	if keep {
		return *stored
	}
	// A stale summary is rebuilt; what retention recorded about the call's
	// output is kept.
	rebuilt := ToolCallPresentation(call)
	if stored.DetailTrimmed || stored.OutputLineCount != nil {
		rebuilt.Source = core.PackedText{}
	}
	presentation := *stored
	// Pre-v20 calls can still have content or raw output even when no
	// result label was recorded. A terminal failure can survive only in
	// the presentation, so check that outcome as well.
	if presentation.GithubItemSuffix == "" && rebuilt.ToolKind == acp.ToolKindExecute &&
		strings.HasPrefix(rebuilt.Summary, "gh ") && toolCallStatus(call) == acp.ToolCallStatusCompleted {
		outcome := ToolOutcome{ExitCode: stored.ExitCode, Signal: stored.Signal}
		if _, protected := HistoryToolName(call); !protected && !outcome.IsError() &&
			(stored.OutputIsError == nil || !*stored.OutputIsError) && !ToolOutputIsError(call, terminals) {
			presentation.GithubItemSuffix = ghShellSuffix(rebuilt.Summary, call, terminals)
		}
	}
	presentation.Summary = rebuilt.Summary + presentation.GithubItemSuffix
	presentation.Source = rebuilt.Source
	presentation.SourceKind = rebuilt.SourceKind
	presentation.ToolKind = rebuilt.ToolKind
	presentation.SummaryVersion = rebuilt.SummaryVersion
	return presentation
}

// UpdateToolCallPresentation applies the presentation-relevant portion of a
// partial ACP update to cached metadata. ACP updates replace only fields that
// are present, so a title update must not erase a summary selected from an
// earlier raw command. A nil rawInput or rawOutput is an absent field.
func UpdateToolCallPresentation(previous *core.ToolCallPresentation, title string, kind *acp.ToolKind, rawInput, rawOutput json.RawMessage) core.ToolCallPresentation {
	return updateToolCallPresentation(previous, title, kind, rawInput, rawOutput, nil, false, core.ToolUpdateState{}, nil, nil)
}

// updateToolCallPresentation also takes the update's content blocks and
// whether the call has failed: Mjolnir tools that name what their result
// reports read both, as a materialized call does.
func updateToolCallPresentation(previous *core.ToolCallPresentation, title string, kind *acp.ToolKind, rawInput, rawOutput json.RawMessage, content []acp.ToolCallContent, failed bool, state core.ToolUpdateState, retainedInput json.RawMessage, diffs []string) core.ToolCallPresentation {
	nextKind := acp.ToolKindOther
	if kind != nil {
		nextKind = *kind
	} else if previous != nil {
		nextKind = previous.ToolKind
	}

	effectiveInput := rawInput
	if effectiveInput == nil {
		effectiveInput = retainedInput
	}
	effectiveCall := &acp.ToolCall{Name: state.Name, Title: title, Kind: &nextKind, RawInput: effectiveInput, RawOutput: rawOutput, Content: content}
	if failed {
		status := acp.ToolCallStatusFailed
		effectiveCall.Status = &status
	}
	if tool, protected := ResolveMjolnirMCPCall(effectiveCall); protected {
		return mjToolPresentation(effectiveCall, tool, previous, state)
	}
	if nextKind != acp.ToolKindExecute {
		return filePresentation(title, nextKind, effectiveInput, state.LocationPaths, diffs, previous)
	}
	if effectiveInput != nil {
		if source := commandSource(effectiveInput); source != nil {
			return presentationFromSource(source, core.ToolSummarySourceKindRawInput, nextKind, title)
		}
	}
	var outputSource toolSummarySource
	if retained, ok := state.OutputCommand.(toolSummarySource); ok {
		outputSource = retained
	} else if rawOutput != nil {
		outputSource = commandSource(rawOutput)
	}
	if outputSource != nil &&
		(effectiveInput != nil || !(previous != nil && previous.SourceKind == core.ToolSummarySourceKindRawInput)) {
		return presentationFromSource(outputSource, core.ToolSummarySourceKindRawOutput, nextKind, title)
	}
	// Replay retains command sources. Its previous summary might instead
	// be a result label from a tool that has since changed identity.
	if !state.TrackedOutput && previous != nil && previous.ToolKind == acp.ToolKindExecute &&
		((rawInput == nil && previous.SourceKind == core.ToolSummarySourceKindRawInput) ||
			(rawInput == nil && rawOutput == nil && previous.SourceKind == core.ToolSummarySourceKindRawOutput)) {
		kept := *previous
		kept.ToolKind = nextKind
		return kept
	}

	return presentationFromTitle(title, nextKind)
}

func commandObject(raw json.RawMessage) jsonvalue.Object {
	if len(raw) == 0 {
		return nil
	}
	value, err := jsonvalue.Parse(raw)
	if err != nil {
		return nil
	}
	object, _ := value.(jsonvalue.Object)
	return object
}

// Keep field selection separate from decoding. A missing field, JSON null
// and a malformed argv have different fallback rules for GitHub tracking.
type commandField struct {
	value any
	args  []any
}

func lookupCommand(object jsonvalue.Object, keys ...string) (commandField, bool) {
	for _, key := range keys {
		if value, found := object.Get(key); found {
			field := commandField{value: value}
			if key != "CommandLine" {
				args, _ := object.Get("args")
				field.args, _ = args.([]any)
			}
			return field, true
		}
	}
	return commandField{}, false
}

func (field commandField) decode() toolSummarySource {
	var argv toolSummarySourceArgv
	var args []any
	switch value := field.value.(type) {
	case string:
		if strings.TrimSpace(value) == "" {
			return nil
		}
		if field.args == nil {
			return toolSummarySourceShell{script: value}
		}
		argv.separateArgs = true
		argv.words = append(argv.words, value)
		args = field.args
	case []any:
		args = value
	default:
		return nil
	}
	for _, arg := range args {
		text, ok := arg.(string)
		if !ok {
			return nil
		}
		argv.words = append(argv.words, text)
	}
	if len(argv.words) == 0 || argv.words[0] == "" {
		return nil
	}
	return argv
}

func commandSource(raw json.RawMessage) toolSummarySource {
	field, _ := lookupCommand(commandObject(raw), "command", "cmd", "CommandLine")
	return field.decode()
}

// DSH's separate arguments are never presentation data. Other argv calls
// can expose a shell script. Preview redaction must run before this step.
func displaySource(source toolSummarySource) toolSummarySource {
	argv, ok := source.(toolSummarySourceArgv)
	if !ok {
		return source
	}
	if argv.separateArgs {
		argv.words = argv.words[:1]
	} else if isShellInterpreter(argv.words[0]) {
		if script, ok := shellScriptArgument(argv.words[1:]); ok {
			return toolSummarySourceShell{script: script}
		}
	}
	return argv
}

const commandPreviewLimit = 256
const credentialMarker = "[redacted:credential]"

// Quote treats a word as an argument. In command position the same word
// can introduce a declaration or arithmetic clause. Ask the Bash parser
// which names need quotes instead of maintaining a second keyword list.
func quotePreviewWord(word string, position int) (string, error) {
	quoted, err := syntax.Quote(word, syntax.LangBash)
	if err != nil || position != 0 || quoted != word {
		return quoted, err
	}
	file, err := parseShell(word)
	if err == nil && len(file.Stmts) == 1 {
		if _, ok := file.Stmts[0].Cmd.(*syntax.CallExpr); ok {
			return word, nil
		}
	}
	// Quote already excluded embedded single quotes and nonprinting bytes.
	return "'" + word + "'", nil
}

// sensitiveCommandPreview never retains arguments or a partial marker.
func sensitiveCommandPreview(name string) string {
	if name == "" || core.RedactHistorySecrets(name) != name || core.SanitizeTerminalText(name) != name {
		return credentialMarker
	}
	base, ok := commandBasename(name)
	if !ok {
		return credentialMarker
	}
	quoted, err := quotePreviewWord(base, 0)
	if err != nil {
		return credentialMarker
	}
	preview := quoted + " " + credentialMarker
	if utf8.RuneCountInString(preview) > commandPreviewLimit {
		return credentialMarker
	}
	return preview
}

// Native adapters may have already replaced a secret. Treat literal
// markers the same way, before quoting argv or discarding any arguments.
func redactCommand(text string) (string, bool) {
	masked := core.RedactHistorySecrets(text)
	_, tail, _ := strings.Cut(masked, "[redacted:")
	return masked, masked != text || strings.Contains(tail, "]")
}

// Check the original joined text before changing any argument. A header
// and its value may be separate entries, and quoting can hide the match.
func (source toolSummarySourceArgv) sensitivePreview() string {
	argv := source.words
	flat := core.SanitizeTerminalText(strings.Join(argv, " "))
	if masked, sensitive := redactCommand(flat); sensitive {
		if !strings.HasPrefix(masked, argv[0]+" ") {
			return credentialMarker
		}
		return sensitiveCommandPreview(argv[0])
	}
	// A structured flag also covers values beginning with whitespace.
	for _, arg := range argv[:len(argv)-1] {
		switch arg {
		case "--password", "--api-key", "--token", "-u":
			return sensitiveCommandPreview(argv[0])
		}
	}
	return ""
}

func commandPreview(source toolSummarySource) string {
	if argv, ok := source.(toolSummarySourceArgv); ok {
		if sensitive := argv.sensitivePreview(); sensitive != "" {
			return sensitive
		}
		words := make([]string, len(argv.words))
		for i, arg := range argv.words {
			if strings.IndexByte(arg, 0) >= 0 {
				return "" // NUL cannot occur in argv.
			}
			words[i] = core.SanitizeTerminalText(arg)
		}
		if words[0] == "" {
			return ""
		}
		argv.words = words
		if sensitive := argv.sensitivePreview(); sensitive != "" {
			return sensitive
		}
		source = argv
	}
	var preview string
	switch display := displaySource(source).(type) {
	case toolSummarySourceShell:
		preview = core.SanitizeTerminalText(display.script)
	case toolSummarySourceArgv:
		words := make([]string, len(display.words))
		for i, arg := range display.words {
			quoted, err := quotePreviewWord(arg, i)
			if err != nil {
				return "" // NUL cannot occur in argv.
			}
			words[i] = quoted
		}
		preview = strings.Join(words, " ")
	}
	if masked, sensitive := redactCommand(preview); sensitive {
		var name string
		if len(preview) <= toolSummarySourceBytes {
			var parser CommandParser
			name, _ = parser.executable(preview, masked)
		}
		return sensitiveCommandPreview(name)
	}
	return preview
}

// ToolCommandPreview keeps one redacted line of command or target
// identity. Protected Mjolnir calls never fall back to raw prose.
func ToolCommandPreview(call *acp.ToolCall) *string {
	return boundedCommandPreview(call, nil)
}

func boundedCommandPreview(call *acp.ToolCall, prior *core.ToolCallPresentation) *string {
	if _, protected := HistoryToolName(call); protected {
		return nil
	}
	input := commandObject(call.RawInput)
	field, _ := lookupCommand(input, "command", "cmd")
	source := field.decode()
	if source == nil {
		source = commandSource(call.RawOutput)
	}
	if source == nil {
		line, _ := input.Get("CommandLine")
		if script, ok := line.(string); ok && strings.TrimSpace(script) != "" {
			source = toolSummarySourceShell{script: script}
		}
	}
	var preview string
	if source != nil {
		preview = commandPreview(source)
	} else {
		for _, key := range []string{"path", "file_path", "filePath", "filepath", "pattern", "Path", "TargetFile", "notebook_path", "target_path", "targetPath", "filename"} {
			value, _ := input.Get(key)
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				preview = text
				break
			}
		}
		if preview == "" && prior != nil && prior.CommandPreview != nil {
			preview = *prior.CommandPreview
		}
		preview = core.SanitizeAndRedactHistory(preview)
	}
	preview = OneLine(preview, commandPreviewLimit)
	if preview == "" {
		return nil
	}
	return &preview
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// Commands may come from a different OS. Only drive and network paths
// identify Windows separators unambiguously enough for a saved preview.
func windowsCommandPath(text string) bool {
	return core.IsAbsoluteForSSH(core.SshHostOsWindows, text)
}

func executableBasename(executable string) string {
	if windowsCommandPath(executable) {
		name, _ := core.ProjectFileName(executable)
		return name
	}
	return path.Base(executable)
}

func launcherName(basename string) string {
	return strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(basename, ".exe"), ".cmd"), ".bat")
}

// Only a recognized Windows launcher makes backslashes in relative names
// separators. Keep its spelling for display and use its stem for lookup.
func summaryExecutableNames(executable string) (display, canonical string) {
	display = executableBasename(executable)
	windows := windowsCommandPath(executable)
	if !path.IsAbs(executable) || windows {
		candidate := display
		if !windows && strings.Contains(executable, `\`) && !strings.HasSuffix(executable, `\`) && !strings.HasSuffix(executable, "/") {
			// ProjectFileName uses host separators for relative paths.
			if name, ok := core.ProjectFileName(strings.ReplaceAll(executable, `\`, "/")); ok && name != "" {
				candidate = name
			}
		}
		lower := strings.ToLower(candidate)
		if stem := launcherName(lower); stem != lower && isSummaryExecutable(stem) {
			return candidate, stem
		}
	}
	return display, launcherName(display)
}

func isShellInterpreterName(basename string) bool {
	switch basename {
	case "sh", "bash", "dash", "zsh":
		return true
	}
	return false
}

func isShellInterpreter(value string) bool {
	return isShellInterpreterName(executableBasename(value))
}

func shellScriptArgument(arguments []string) (string, bool) {
	index, ok := shellScriptIndex(arguments)
	if !ok {
		return "", false
	}
	return arguments[index], true
}

// shellScriptIndex is where the script a shell runs with `-c` is among its
// arguments.
func shellScriptIndex(arguments []string) (int, bool) {
	for index, argument := range arguments {
		if argument == "--" {
			return 0, false
		}
		if argument == "-c" || argument == "--command" ||
			(strings.HasPrefix(argument, "-") && !strings.HasPrefix(argument, "--") && strings.Contains(argument[1:], "c")) {
			if index+1 < len(arguments) {
				return index + 1, true
			}
			return 0, false
		}
	}
	return 0, false
}

func singleShellCall(command string) *syntax.CallExpr {
	file, err := parseShell(command)
	if err != nil || len(file.Stmts) != 1 {
		return nil
	}
	stmt := file.Stmts[0]
	if stmt.Negated || stmt.Background || stmt.Coprocess || len(stmt.Redirs) != 0 {
		return nil
	}
	// Only the name and its arguments: an environment assignment before the
	// shell is part of what the command does.
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) != 0 || len(call.Args) == 0 {
		return nil
	}
	return call
}

// wrappedShellScript is the script of a command that is nothing but a shell
// running one `-c` script, such as `/bin/bash -lc "python3 x.py"`. Codex
// reports some commands with the shell it wraps every command in, as one
// string. The wrapper says no more there than it does in an argv call, which
// drops it the same way.
func wrappedShellScript(command string) (string, bool) {
	call := singleShellCall(command)
	if call == nil {
		return "", false
	}
	name, ok := shellExecutable(call.Args[0], command)
	if !ok || !isShellInterpreter(name) {
		return "", false
	}
	arguments := call.Args[1:]
	words := make([]string, len(arguments))
	for i, argument := range arguments {
		words[i] = wordText(argument, command)
	}
	index, ok := shellScriptIndex(words)
	if !ok {
		return "", false
	}
	return shellLiteralText(arguments[index], command)
}

// shellLiteralText is the text a shell passes on for a quoted or plain word.
// Codex quotes a script holding both kinds of quote as several quoted pieces
// in a row, such as `"rg '"'^fn'"' src"`, so a word is the text of its pieces.
// A double-quoted piece keeps its expansions as written.
func shellLiteralText(word *syntax.Word, source string) (string, bool) {
	// Decode quoted components even when unquoted backslashes separate
	// directories instead of escaping characters.
	windowsPath := windowsCommandPath(wordText(word, source))
	var joined strings.Builder
	for _, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			raw, ok := sourceSpan(source, part.ValuePos, part.ValueEnd)
			if !ok {
				return "", false
			}
			if !windowsPath {
				raw = unescapeWord(raw)
			}
			joined.WriteString(raw)
		case *syntax.SglQuoted:
			// syntax.Quote uses ANSI-C quotes for nonprinting argv bytes.
			// Decode only this literal part, never expand the surrounding word.
			if part.Dollar {
				value, err := expand.Literal(nil, &syntax.Word{Parts: []syntax.WordPart{part}})
				if err != nil || !utf8.ValidString(value) {
					return "", false
				}
				joined.WriteString(value)
			} else {
				joined.WriteString(part.Value)
			}
		case *syntax.DblQuoted:
			if part.Dollar {
				return "", false
			}
			raw, ok := sourceSpan(source, part.Left, part.End())
			if !ok || len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
				return "", false
			}
			// A native double-quoted UNC path starts with two backslashes.
			// A shell-quoted argv entry doubles those again.
			text := raw[1 : len(raw)-1]
			decoded := unescapeDoubleQuoted(text)
			if windowsCommandPath(text) && !windowsCommandPath(decoded) {
				decoded = text
			}
			joined.WriteString(decoded)
		default:
			return "", false
		}
	}
	return joined.String(), true
}

// unescapeWord is the text of an unquoted word, where a backslash escapes any
// character and a backslash before a newline joins the lines.
func unescapeWord(text string) string {
	var unescaped strings.Builder
	characters := []rune(text)
	for i := 0; i < len(characters); i++ {
		if characters[i] != '\\' {
			unescaped.WriteRune(characters[i])
			continue
		}
		i++
		if i < len(characters) && characters[i] != '\n' {
			unescaped.WriteRune(characters[i])
		}
	}
	return unescaped.String()
}

// unescapeDoubleQuoted is the text a shell reads from inside double quotes,
// where a backslash escapes only `$`, a backquote, `"`, a backslash, and a
// newline.
func unescapeDoubleQuoted(text string) string {
	var unescaped strings.Builder
	characters := []rune(text)
	for i := 0; i < len(characters); i++ {
		character := characters[i]
		if character == '\\' && i+1 < len(characters) {
			switch characters[i+1] {
			case '$', '`', '"', '\\':
				i++
				unescaped.WriteRune(characters[i])
				continue
			case '\n':
				i++
				continue
			}
		}
		unescaped.WriteRune(character)
	}
	return unescaped.String()
}

func presentationFromSource(source toolSummarySource, sourceKind core.ToolSummarySourceKind, toolKind acp.ToolKind, title string) core.ToolCallPresentation {
	var text, summary string
	switch source := displaySource(source).(type) {
	case toolSummarySourceShell:
		bounded := boundSummarySource(source.script)
		script, wrapped := wrappedShellScript(bounded)
		inner, summarized := "", false
		if wrapped {
			inner, summarized = summarizeShell(script, 1)
		}
		if summarized {
			text, summary = script, inner
		} else {
			var ok bool
			if summary, ok = summarizeShell(bounded, 0); !ok {
				if summary, ok = firstMeaningfulToken(title); !ok {
					summary = "tool"
				}
			}
			text = bounded
		}
	case toolSummarySourceArgv:
		joined := strings.Join(source.words, " ")
		text = boundSummarySource(joined)
		var ok bool
		if summary, ok = summarizeInvocation(source.words[0], source.words[1:]); !ok {
			if summary, ok = firstMeaningfulToken(title); !ok {
				summary = "tool"
			}
		}
	}
	return core.ToolCallPresentation{
		Summary:        summary,
		Source:         core.NewPackedText(text),
		SourceKind:     sourceKind,
		ToolKind:       toolKind,
		SummaryVersion: ToolSummaryVersion,
	}
}

func presentationFromTitle(title string, toolKind acp.ToolKind) core.ToolCallPresentation {
	source := titleSource(title)
	bounded := boundSummarySource(source)
	var summary string
	var ok bool
	switch {
	case toolKind == acp.ToolKindExecute:
		if summary, ok = summarizeShell(bounded, 0); !ok {
			if summary, ok = firstMeaningfulToken(bounded); !ok {
				summary = "tool"
			}
		}
	case strings.HasSuffix(strings.TrimRightFunc(bounded, unicode.IsSpace), "?"):
		// A question tool (Claude's AskUserQuestion) is titled with the
		// question; its first word alone ("Which") says nothing.
		summary = strings.TrimSpace(bounded)
	default:
		if summary, ok = firstMeaningfulToken(bounded); !ok {
			summary = "tool"
		}
	}
	return core.ToolCallPresentation{
		Summary:        summary,
		Source:         core.NewPackedText(bounded),
		SourceKind:     core.ToolSummarySourceKindTitle,
		ToolKind:       toolKind,
		SummaryVersion: ToolSummaryVersion,
	}
}

// ToolDisplayTitle is the short name shown for a call to one of Mjolnir's
// own MCP servers (`mj-agents`, `mj-review`, `mj-memory`; Codex registers
// them as `mj_agents` and so on): `mj_<tool>`. Harnesses title such a call
// `mcp__<server>__<tool>`, `mcp:<server>/<tool>`, `mcp.<server>.<tool>`,
// `<server>.<tool>`, Codex ACP's `<server>: <tool>`,
// `<server>_<tool>` with a hyphen server name (OpenCode
// titles `mj-agents_spawn_worker`), or Antigravity's `Run mcp_<server>_<tool>` /
// `mcp_<server>_<tool>`, dsh-acp's spaced `mcp  <server>  <tool words>`
// (followed by any argument), sometimes followed by a bracketed status
// such as ` [in_progress]`, which is kept. For any other tool titled
// `Run <tool>`
// (a single tool-name token, optionally followed by a bracketed status),
// the leading `Run ` prefix is stripped. Multi-word titles and other
// strings are left alone. Stored titles and the logic that matches on them
// keep the raw spelling.
func ToolDisplayTitle(title string) string {
	if tool, suffix, ok := core.ParseMjolnirMCPToolTitle(title); ok {
		return tool.DisplayName() + suffix
	}
	name, suffix, strippedRun, ok := core.ToolTitleToken(title)
	if !ok {
		return title
	}
	if strippedRun && !core.IsToolNameToken(name) {
		return title
	}
	if strippedRun {
		return name + suffix
	}
	return title
}

func titleSource(title string) string {
	title = strings.TrimSpace(title)
	if display := ToolDisplayTitle(title); display != title {
		return display
	}
	if rest, ok := strings.CutPrefix(title, "Running:"); ok {
		title = strings.TrimSpace(rest)
	} else if rest, ok := strings.CutPrefix(title, "Starting background:"); ok {
		title = strings.TrimSpace(rest)
	}
	if inner, ok := strings.CutPrefix(title, "Execute `"); ok {
		if inner, ok := strings.CutSuffix(inner, "`"); ok {
			return inner
		}
	}
	return title
}

func firstMeaningfulToken(value string) (string, bool) {
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return "", false
	}
	token := strings.TrimFunc(fields[0], func(character rune) bool {
		return !rustIsAlphanumeric(character) && character != '/' && character != '.' && character != '_'
	})
	if token == "" {
		return "", false
	}
	return strings.Trim(token, "'\"`"), true
}

// rustIsAlphanumeric is Rust's char::is_alphanumeric: the Alphabetic or
// Numeric property.
func rustIsAlphanumeric(c rune) bool {
	return unicode.In(c, unicode.L, unicode.Nl, unicode.Other_Alphabetic, unicode.Nd, unicode.No)
}

func boundSummarySource(source string) string {
	if len(source) <= toolSummarySourceBytes {
		return source
	}
	end := toolSummarySourceBytes
	for !utf8.RuneStart(source[end]) {
		end--
	}
	return source[:end]
}

type shellSummary struct {
	text       string
	named      bool
	needsGroup bool
}

func (s shellSummary) grouped() string {
	if s.needsGroup {
		return "{ " + s.text + " }"
	}
	return s.text
}

func summarizeShell(source string, nesting int) (string, bool) {
	summary, ok := summarizeShellSummary(boundSummarySource(source), nesting)
	return summary.text, ok
}

func summarizeShellSummary(source string, nesting int) (shellSummary, bool) {
	// SSH chains need no quoting, so the byte bound alone cannot bound their
	// recursive parsing. Keep nested shell scripts within the same budget.
	if nesting >= toolSummaryMaxNesting {
		return shellSummary{text: "…", named: true}, true
	}
	file, err := parseShell(source)
	if err != nil {
		return shellSummary{}, false
	}
	summary := collectShell(file, source, nesting)
	// A script whose every command is named by an expansion says nothing the
	// tool's title does not.
	if !summary.named {
		return shellSummary{}, false
	}
	return summary, true
}

func collectShell(root syntax.Node, source string, nesting int) shellSummary {
	collector := shellCollector{source: source, nesting: nesting}
	syntax.Walk(root, collector.visit)
	commands, operators := collector.commands, collector.operators
	if len(commands) == 0 {
		return shellSummary{}
	}
	slices.SortStableFunc(commands, func(a, b shellCommandToken) int { return cmp.Compare(a.start, b.start) })
	slices.SortStableFunc(operators, func(a, b shellOperatorToken) int { return cmp.Compare(a.start, b.start) })

	var out strings.Builder
	var hasRedirect, named bool
	for i := range commands {
		cmd := &commands[i]
		if i > 0 {
			sep := shellSeparatorBetween(&commands[i-1], cmd, operators)
			out.WriteByte(' ')
			out.WriteString(sep.kind)
			out.WriteByte(' ')
		}
		out.WriteString(cmd.summary)
		hasRedirect = hasRedirect || cmd.hasRedirect
		named = named || cmd.named
	}
	return shellSummary{
		text:       out.String(),
		named:      named,
		needsGroup: len(commands) > 1 || hasRedirect,
	}
}

type shellCommandToken struct {
	start       int
	end         int
	summary     string
	hasRedirect bool
	named       bool
}

type shellOperatorToken struct {
	start int
	kind  string
}

// shellCollector gathers what summarizeShell reads from a parsed script: its
// commands and the operators between them.
type shellCollector struct {
	source    string
	nesting   int
	commands  []shellCommandToken
	operators []shellOperatorToken
}

func isRedirectOnlyCall(call *syntax.CallExpr, source string) bool {
	if len(call.Args) == 0 {
		return true
	}
	name := wordText(call.Args[0], source)
	return isNonCommandBuiltin(name) || (len(call.Args) == 1 && name == ":")
}

// visit is a syntax.Walk callback.
func (c *shellCollector) visit(node syntax.Node) bool {
	switch node := node.(type) {
	case *syntax.CmdSubst, *syntax.ProcSubst:
		// What runs inside an expansion is not a step of the script.
		return false
	case *syntax.Stmt:
		if node.Background {
			c.operators = append(c.operators, shellOperatorToken{start: int(node.Semicolon.Offset()), kind: "&"})
		} else if node.Semicolon.IsValid() {
			c.operators = append(c.operators, shellOperatorToken{start: int(node.Semicolon.Offset()), kind: ";"})
		}
		redirs := fileRedirects(node.Redirs, c.source)
		var summary string
		var start, end int
		var named bool
		switch cmd := node.Cmd.(type) {
		case nil:
		case *syntax.CallExpr:
			if isRedirectOnlyCall(cmd, c.source) {
				if len(cmd.Args) == 0 && len(cmd.Assigns) > 0 {
					c.assignmentSubstitutions(cmd)
				}
			} else {
				summary, named = summarizeCall(cmd, c.source, c.nesting)
				if !named {
					summary = unnamedCommandSummary
				}
				start, end = int(cmd.Pos().Offset()), int(cmd.End().Offset())
			}
		case *syntax.DeclClause:
			// `export T="$(git rev-parse HEAD)"` runs its substitutions.
			c.assignmentSubstitutions(cmd)
		case *syntax.Subshell:
			// Parentheses are meaningful only for subshells that contain a
			// command we retained.
			if inner := collectShell(cmd, c.source, c.nesting); inner.text != "" {
				summary = "(" + inner.text + ")"
				start, end = int(cmd.Pos().Offset()), int(cmd.End().Offset())
				named = inner.named
			}
		default:
			// Unredirected control structures stay flat; redirected compounds
			// keep their scope so the redirect does not appear to target only
			// the last command inside them.
			if redirs.summary == "" {
				return true
			}
			if inner := collectShell(cmd, c.source, c.nesting); inner.text != "" {
				summary = inner.grouped()
				start, end = int(cmd.Pos().Offset()), int(cmd.End().Offset())
				named = inner.named
			}
		}
		if summary != "" {
			hasRedirect := redirs.summary != ""
			if hasRedirect {
				start = min(start, redirs.start)
				end = max(end, redirs.end)
				summary += " " + redirs.summary
				named = true
			}
			c.commands = append(c.commands, shellCommandToken{
				start: start, end: end, summary: summary, hasRedirect: hasRedirect, named: named,
			})
		} else if redirs.summary != "" {
			c.commands = append(c.commands, shellCommandToken{
				start: redirs.start, end: redirs.end, summary: redirs.summary, hasRedirect: true, named: true,
			})
		}
		return false
	case *syntax.BinaryCmd:
		c.operators = append(c.operators, shellOperatorToken{start: int(node.OpPos.Offset()), kind: node.Op.String()})
	}
	return true
}

func (c *shellCollector) assignmentSubstitutions(node syntax.Node) {
	syntax.Walk(node, func(inner syntax.Node) bool {
		substitution, ok := inner.(*syntax.CmdSubst)
		if !ok {
			return true
		}
		for _, stmt := range substitution.Stmts {
			syntax.Walk(stmt, c.visit)
		}
		return false
	})
}

func shellSeparatorBetween(previous, next *shellCommandToken, operators []shellOperatorToken) shellOperatorToken {
	var semicolon *shellOperatorToken
	for i := range operators {
		operator := &operators[i]
		if operator.start < previous.end || operator.start >= next.start {
			continue
		}
		if operator.kind != ";" {
			return *operator
		}
		if semicolon == nil {
			semicolon = operator
		}
	}
	if semicolon != nil {
		return *semicolon
	}
	return shellOperatorToken{start: previous.end, kind: ";"}
}

// invocationArgument is one argument of a parsed invocation. value is its
// text without matching quotes; literal is false when the text contains an
// expansion, so value is not what the program receives.
type invocationArgument struct {
	word    *syntax.Word
	source  string
	value   string
	literal bool
}

func summarizeCall(call *syntax.CallExpr, source string, nesting int) (string, bool) {
	executable, ok := shellExecutable(call.Args[0], source)
	if !ok {
		return "", false
	}
	return summarizeInvocationWithLiterals(executable, shellInvocationArguments(call, source), nesting)
}

func shellInvocationArguments(call *syntax.CallExpr, source string) []invocationArgument {
	arguments := make([]invocationArgument, len(call.Args)-1)
	for i, argument := range call.Args[1:] {
		text := strings.TrimSpace(wordText(argument, source))
		arguments[i] = invocationArgument{word: argument, source: source, value: stripMatchingQuotes(text), literal: text != "" && !isDynamicWord(argument)}
	}
	return arguments
}

func summarizeInvocation(executable string, arguments []string) (string, bool) {
	return summarizeInvocationWithLiterals(executable, literalInvocationArguments(arguments), 0)
}

func literalInvocationArguments(arguments []string) []invocationArgument {
	literals := make([]invocationArgument, len(arguments))
	for i, value := range arguments {
		literals[i] = invocationArgument{value: value, literal: true}
	}
	return literals
}

// literalVerb never searches past an option or expansion for a later word.
func literalVerb(arguments []invocationArgument, index int) string {
	if index >= len(arguments) || !arguments[index].literal || strings.HasPrefix(arguments[index].value, "-") {
		return ""
	}
	return arguments[index].value
}

func summarizeInvocationWithLiterals(executable string, arguments []invocationArgument, nesting int) (string, bool) {
	// Both the shell reader and argv input already supply a literal name.
	if executable == "" {
		return "", false
	}
	var words []string
	// Reuse the invocation rules at each wrapper, consuming arguments rather
	// than growing the call stack for long chains of nested commands.
invocations:
	for {
		display, basename := summaryExecutableNames(executable)
		if isShellInterpreterName(display) {
			words = append(words, summarizeShellInvocation(display, arguments, nesting))
			break invocations
		}
		// Display an executable containing spaces as one shell word.
		words = append(words, strings.ReplaceAll(display, " ", `\ `))
		if !isSummaryExecutable(basename) {
			words = append(words, invocationFiles(basename, arguments)...)
			break invocations
		}
		index := 0

		if (basename == "cargo" || basename == "mbx") && len(arguments) > 0 &&
			arguments[0].literal && strings.HasPrefix(arguments[0].value, "+") && len(arguments[0].value) > 1 {
			index++
		}

		var firstVerb string
		for {
			if index >= len(arguments) {
				break invocations
			}
			argument := arguments[index]
			if !argument.literal {
				break invocations
			}
			if (basename == "make" || basename == "gmake") && !strings.HasPrefix(argument.value, "-") && strings.Contains(argument.value, "=") {
				index++
				continue
			}
			if strings.HasPrefix(argument.value, "-") {
				if basename == "npx" && argument.value == "--" {
					if program := literalVerb(arguments, index+1); program != "" {
						words = append(words, program)
					}
					break invocations
				}
				if tool, ok := strings.CutPrefix(argument.value, "-t"); basename == "ninja" && ok {
					if tool == "" {
						tool = literalVerb(arguments, index+1)
					}
					if tool == "clean" || tool == "targets" {
						words = append(words, "-t", tool)
					}
					break invocations
				}
				if basename == "cmake" && slices.Contains([]string{"--build", "--install", "--workflow"}, argument.value) {
					firstVerb = argument.value
					break
				}
				if consumed, ok := knownOptionArguments(basename, nil, arguments, index); ok {
					index += consumed
					continue
				}
				break invocations
			}
			firstVerb = argument.value
			break
		}

		if basename == "ssh" {
			words = append(words, firstVerb)
			index++
			// OpenSSH also accepts options after the destination. The rest
			// is joined with spaces and interpreted by the remote shell.
			for index < len(arguments) {
				argument := arguments[index]
				if !argument.literal || !strings.HasPrefix(argument.value, "-") {
					break
				}
				consumed, ok := knownOptionArguments("ssh", nil, arguments, index)
				if !ok {
					break invocations
				}
				index += consumed
				if argument.value == "--" {
					break
				}
			}
			values := make([]string, 0, len(arguments)-index)
			for _, argument := range arguments[index:] {
				values = append(values, argument.value)
			}
			script := strings.Join(values, " ")
			if script != "" {
				if inner, ok := summarizeShellSummary(script, nesting+1); ok {
					words = append(words, inner.grouped())
				}
			}
			break invocations
		}

		if basename == "timeout" {
			duration := firstVerb
			if last := len(duration) - 1; last >= 0 && strings.IndexByte("smhd", duration[last]) >= 0 {
				duration = duration[:last]
			}
			if parsesAsRustF64(duration) {
				index++
				if index >= len(arguments) || !arguments[index].literal {
					break invocations
				}
				firstVerb = arguments[index].value
			}
		}

		if basename == "nice" || basename == "timeout" {
			if firstVerb == "" {
				break invocations
			}
			executable = firstVerb
			arguments = arguments[index+1:]
			continue
		}
		words = append(words, firstVerb)

		if basename == "dotnet" && firstVerb == "sln" {
			action := literalVerb(arguments, index+1)
			switch strings.ToLower(path.Ext(action)) {
			case ".sln", ".slnx":
				action = literalVerb(arguments, index+2)
			}
			if action == "add" || action == "list" {
				words = append(words, action)
			}
			break invocations
		}

		if allowsSecondVerb(basename, firstVerb) {
			group := firstVerb
			for index+1 < len(arguments) {
				argument := arguments[index+1]
				if !argument.literal || !strings.HasPrefix(argument.value, "-") {
					break
				}
				consumed, ok := knownOptionArguments(basename, &group, arguments, index+1)
				if !ok {
					break
				}
				index += consumed
			}
		}
		if allowsSecondVerb(basename, firstVerb) && index+1 < len(arguments) {
			argument := arguments[index+1]
			if argument.literal && !strings.HasPrefix(argument.value, "-") && argument.value != "--" {
				// `uv run` is followed by a program, which may be given as a
				// path.
				if basename == "uv" && firstVerb == "run" {
					if argument.value == "" {
						break invocations
					}
					executable = argument.value
					arguments = arguments[index+2:]
					continue
				}
				words = append(words, argument.value)
				if basename == "gh" && (firstVerb == "issue" || firstVerb == "pr") {
					if argument.value == "view" {
						if target, _ := ghView(arguments); target != "" {
							words = append(words, target)
						}
					} else {
						words = append(words, ghShellTargets(firstVerb, argument.value, arguments[index+2:])...)
					}
				}
			}
		}
		break invocations
	}
	return strings.Join(words, " "), true
}

// parsesAsRustF64 reports whether Rust's `str::parse::<f64>` accepts text:
// an optionally signed decimal number, `inf`, `infinity` or `nan` in any
// case. strconv.ParseFloat also reads Go's hexadecimal floats and digit
// separators, which Rust does not.
func parsesAsRustF64(text string) bool {
	body := text
	if body != "" && (body[0] == '+' || body[0] == '-') {
		body = body[1:]
	}
	switch strings.ToLower(body) {
	case "inf", "infinity", "nan":
		return true
	}
	if body == "" || strings.ContainsRune(body, '_') {
		return false
	}
	for _, c := range body {
		if !(c >= '0' && c <= '9' || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-') {
			return false
		}
	}
	_, err := strconv.ParseFloat(body, 64)
	return err == nil || errors.Is(err, strconv.ErrRange)
}

// summarizeShellInvocation: a shell is named without its directory, and the
// script it runs with `-c` is summarized in its own right, so
// `/bin/bash -c "python x.py"` reads `bash -c python`. The script is parsed
// even when it contains an expansion, because only its command names matter
// here.
func summarizeShellInvocation(shell string, arguments []invocationArgument, nesting int) string {
	values := make([]string, len(arguments))
	for i, argument := range arguments {
		values[i] = argument.value
	}
	script, ok := shellScriptArgument(values)
	if !ok {
		if files := invocationFiles(shell, arguments); len(files) > 0 {
			return shell + " " + files[0]
		}
		return shell
	}
	if inner, ok := summarizeShellSummary(script, nesting+1); ok {
		return fmt.Sprintf("%s -c %s", shell, inner.grouped())
	}
	return shell + " -c"
}

func isSummaryExecutable(basename string) bool {
	switch basename {
	case "git", "gh", "cargo", "rustup", "npm", "pnpm", "yarn", "bun", "uv", "pip", "pip3",
		"docker", "podman", "nice", "timeout", "ssh", "mbx", "mj", "tmux", "go", "go-dev", "golangci-lint":
		return true
	case "make", "gmake", "cmake", "ninja", "meson", "conan", "vcpkg",
		"dotnet", "nuget", "mvn", "mvnw", "gradle", "gradlew", "ant",
		"npx", "corepack", "deno", "composer", "artisan",
		"poetry", "pipenv", "conda", "mamba", "hatch", "rye", "pdm",
		"bundle", "bundler", "gem", "rake", "rails", "sbt", "scala", "scala-cli", "cs":
		return true
	}
	return false
}

func allowsSecondVerb(basename, firstVerb string) bool {
	in := func(verbs ...string) bool {
		for _, verb := range verbs {
			if firstVerb == verb {
				return true
			}
		}
		return false
	}
	switch basename {
	// Only commands whose next word is always a subcommand: `git config`
	// and `git reflog` also take a key or ref there.
	case "git":
		return in("bisect", "bundle", "hook", "lfs", "maintenance", "notes", "remote",
			"sparse-checkout", "stash", "submodule", "worktree")
	case "gh":
		return in("alias", "auth", "cache", "codespace", "config", "extension", "gist",
			"gpg-key", "issue", "label", "org", "pr", "project", "release", "repo", "ruleset",
			"run", "search", "secret", "ssh-key", "variable", "workflow")
	case "docker":
		return in("buildx", "compose", "config", "context", "container", "image", "manifest",
			"network", "node", "plugin", "secret", "service", "stack", "swarm", "system",
			"trust", "volume")
	case "podman":
		return in("artifact", "container", "farm", "generate", "image", "machine", "manifest",
			"network", "play", "pod", "secret", "system", "volume")
	case "uv":
		return in("cache", "pip", "python", "run", "tool")
	case "npm":
		return in("run", "run-script")
	case "pnpm", "yarn", "bun":
		return firstVerb == "run"
	case "mbx":
		return in("cache", "explain", "settings")
	case "mj":
		return in("daemon", "doctor", "ec2", "image", "import", "recover", "review", "setup", "ui", "workspaces")
	case "rustup":
		return in("component", "override", "target", "toolchain")
	case "go", "go-dev":
		return in("mod", "work", "tool")
	case "dotnet":
		return in("nuget", "tool", "workload", "new")
	case "meson":
		return firstVerb == "subprojects"
	case "conan":
		return in("cache", "config", "profile", "remote")
	case "corepack":
		return in("npm", "pnpm", "yarn")
	case "deno":
		return firstVerb == "task"
	case "poetry":
		return in("cache", "env", "self", "source")
	case "conda", "mamba":
		return firstVerb == "env"
	case "hatch":
		return in("env", "python")
	case "pdm":
		return in("cache", "python", "self", "venv")
	case "bundle", "bundler":
		return firstVerb == "exec"
	case "rails":
		return in("generate", "destroy")
	}
	return false
}

// knownOptionArguments is how many arguments the option at index takes for
// basename, given the mj group it follows (nil before any group).
func knownOptionArguments(basename string, group *string, arguments []invocationArgument, index int) (int, bool) {
	if index >= len(arguments) {
		return 0, false
	}
	option := arguments[index].value
	// nextLiteral is Rust's `arguments.get(index + 1).filter(literal).map(|_| 2)`.
	nextLiteral := func() (int, bool) {
		if index+1 < len(arguments) && arguments[index+1].literal {
			return 2, true
		}
		return 0, false
	}
	if option == "--" {
		switch basename {
		case "nice", "timeout", "ssh":
			return 1, true
		}
		return 0, false
	}
	if basename == "make" || basename == "gmake" {
		// Make's jobs option has an optional numeric operand; a target may follow -j directly.
		if option == "-j" || option == "--jobs" {
			if index+1 < len(arguments) && arguments[index+1].literal {
				if _, err := strconv.ParseUint(arguments[index+1].value, 10, 64); err == nil {
					return 2, true
				}
			}
			return 1, true
		}
		for _, prefix := range []string{"-j", "--jobs="} {
			if value, ok := strings.CutPrefix(option, prefix); ok && value != "" {
				_, err := strconv.ParseUint(value, 10, 64)
				return 1, err == nil
			}
		}
	}
	if basename == "ssh" {
		// Short flags can be bundled; a value-taking option consumes the
		// remainder of its bundle, or the next argument when there is none.
		flags, ok := strings.CutPrefix(option, "-")
		if !ok {
			return 0, false
		}
		for offset, flag := range flags {
			if strings.ContainsRune("BbcDEeFIiJLlmOoPpQRSWw", flag) {
				if offset+utf8.RuneLen(flag) < len(flags) {
					return 1, true
				}
				return nextLiteral()
			}
			if !strings.ContainsRune("46AaCfGgKkMNnqsTtVvXxYy", flag) {
				return 0, false
			}
		}
		if flags == "" {
			return 0, false
		}
		return 1, true
	}
	optionName, attachedValue := option, false
	if name, _, ok := strings.Cut(option, "="); ok {
		optionName, attachedValue = name, true
	}
	if basename == "nice" && strings.HasPrefix(option, "-") && len(option) > 1 && parsesAsRustI32(option[1:]) {
		return 1, true
	}
	if basename == "nice" {
		if value, ok := strings.CutPrefix(option, "-n"); ok && value != "" && parsesAsRustI32(value) {
			return 1, true
		}
	}
	hasAnyPrefix := func(prefixes ...string) bool {
		for _, prefix := range prefixes {
			if strings.HasPrefix(option, prefix) {
				return true
			}
		}
		return false
	}
	isOneOf := func(names ...string) bool {
		return slices.Contains(names, optionName)
	}
	attachedShortValue := false
	switch basename {
	case "git":
		attachedShortValue = hasAnyPrefix("-C", "-c")
	case "make", "gmake":
		attachedShortValue = hasAnyPrefix("-C", "-f", "-I")
	case "ninja":
		attachedShortValue = hasAnyPrefix("-C", "-f", "-j", "-k", "-l")
	case "mvn", "mvnw":
		attachedShortValue = hasAnyPrefix("-D")
	case "gradle", "gradlew":
		attachedShortValue = hasAnyPrefix("-D", "-P")
	case "gh":
		attachedShortValue = hasAnyPrefix("-R")
	case "docker", "podman":
		attachedShortValue = hasAnyPrefix("-H")
	case "mj":
		attachedShortValue = hasAnyPrefix("-i")
	case "timeout":
		attachedShortValue = hasAnyPrefix("-s", "-k")
	case "tmux":
		attachedShortValue = hasAnyPrefix("-L", "-S", "-f", "-c", "-T")
	}
	attachedShortValue = attachedShortValue && len(option) > 2
	takesValue := false
	switch basename {
	case "git":
		takesValue = isOneOf("-C", "-c", "--config-env", "--exec-path", "--git-dir", "--namespace",
			"--super-prefix", "--work-tree")
	case "go":
		takesValue = isOneOf("-C", "--C")
	case "make", "gmake":
		takesValue = isOneOf("-C", "--directory", "-f", "--file", "--makefile", "-I", "--include-dir")
	case "ninja":
		takesValue = isOneOf("-C", "-f", "-j", "-k", "-l", "-d")
	case "mvn", "mvnw":
		takesValue = isOneOf("-f", "--file", "-s", "--settings", "-pl", "--projects", "-P", "--activate-profiles", "-D", "--define", "-T", "--threads")
	case "gradle", "gradlew":
		takesValue = isOneOf("-p", "--project-dir", "-g", "--gradle-user-home", "--console", "-I", "--init-script", "-D", "--system-prop", "-P", "--project-prop")
	case "npx":
		takesValue = isOneOf("-p", "--package", "--cache", "--registry")
	case "gh":
		takesValue = isOneOf("-R", "--hostname", "--repo", "--jq", "--template")
	case "cargo":
		takesValue = isOneOf("--manifest-path", "--target-dir", "--config", "--color")
	case "npm", "pnpm", "yarn", "bun":
		takesValue = isOneOf("--cwd", "--dir", "--prefix", "--registry", "--userconfig")
	case "uv":
		takesValue = isOneOf("--directory", "--project", "--python")
	case "rustup":
		takesValue = isOneOf("--toolchain")
	case "mj":
		takesValue = isOneOf("-i", "--instance") || (group == nil && optionName == "--workspace")
	case "tmux":
		takesValue = isOneOf("-L", "-S", "-f", "-c", "-T")
	case "nice":
		takesValue = isOneOf("-n", "--adjustment")
	case "timeout":
		takesValue = isOneOf("-s", "--signal", "-k", "--kill-after")
	case "docker", "podman":
		takesValue = isOneOf("-H", "--config", "--connection", "--context", "--host", "--log-level")
	}
	if attachedShortValue {
		return 1, true
	}
	if attachedValue {
		if takesValue {
			return 1, true
		}
		return 0, false
	}
	if takesValue {
		return nextLiteral()
	}
	knownFlag := false
	switch basename {
	case "git":
		knownFlag = isOneOf("-p", "--paginate", "-P", "--no-pager", "--bare", "--literal-pathspecs",
			"--glob-pathspecs", "--noglob-pathspecs", "--icase-pathspecs", "--no-optional-locks",
			"--no-advice")
	case "cargo":
		knownFlag = isOneOf("-q", "--quiet", "-v", "--verbose", "--locked", "--offline", "--frozen")
	case "npm", "pnpm", "yarn", "bun":
		knownFlag = isOneOf("-g", "--global", "--silent")
	case "uv":
		knownFlag = isOneOf("-q", "--quiet", "-v", "--verbose", "--offline")
	case "rustup":
		knownFlag = isOneOf("-q", "--quiet", "-v", "--verbose")
	case "docker", "podman":
		knownFlag = isOneOf("-D", "--debug", "--tls")
	case "mj":
		knownFlag = optionName == "--no-splash" || (group != nil && *group == "ui" && optionName == "--json")
	case "tmux":
		knownFlag = isOneOf("-2", "-C", "-CC", "-D", "-l", "-N", "-u", "-v")
	case "go", "go-dev":
		knownFlag = group != nil && *group == "tool" && optionName == "-n"
	case "make", "gmake":
		knownFlag = isOneOf("-s", "--silent", "--quiet", "-n", "--just-print", "--dry-run", "-k", "--keep-going", "-B", "--always-make")
	case "ninja":
		knownFlag = isOneOf("-v", "--verbose", "-n", "--quiet")
	case "mvn", "mvnw":
		knownFlag = isOneOf("-q", "--quiet", "-B", "--batch-mode", "-e", "--errors", "-X", "--debug", "-o", "--offline", "-U", "--update-snapshots", "-ntp", "--no-transfer-progress")
	case "gradle", "gradlew":
		knownFlag = isOneOf("--no-daemon", "--daemon", "--offline", "-q", "--quiet", "-i", "--info", "-d", "--debug", "-s", "--stacktrace", "--parallel", "--no-parallel", "--build-cache", "--no-build-cache")
	case "npx":
		knownFlag = isOneOf("-y", "--yes", "--no", "-q", "--quiet")
	case "timeout":
		knownFlag = isOneOf("-f", "--foreground", "-p", "--preserve-status", "-v", "--verbose")
	}
	if knownFlag {
		return 1, true
	}
	return 0, false
}

// parsesAsRustI32 reports whether Rust's `str::parse::<i32>` accepts text:
// an optional sign and decimal digits within range.
func parsesAsRustI32(text string) bool {
	_, err := strconv.ParseInt(text, 10, 32)
	return err == nil
}

func stripMatchingQuotes(value string) string {
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		return value[1 : len(value)-1]
	}
	if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
		return value[1 : len(value)-1]
	}
	return value
}

// ToolInputText reads string arguments as text, including their real line
// breaks. Other values keep their JSON structure; the renderer wraps rather
// than clips it.
func ToolInputText(input json.RawMessage) string {
	value, err := jsonvalue.Parse(input)
	if err != nil {
		return core.SanitizeTerminalText(string(input))
	}
	var text string
	if object, ok := value.(jsonvalue.Object); ok && len(object) != 0 {
		parts := make([]string, len(object))
		for i, member := range object {
			parts[i] = member.Key + ":\n" + jsonValueText(member.Value)
		}
		text = strings.Join(parts, "\n\n")
	} else {
		text = jsonValueText(value)
	}
	return core.SanitizeTerminalText(text)
}

// jsonValueText is a string's own text, or any other value as
// serde_json::to_string_pretty writes it.
func jsonValueText(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return prettyJSON(value)
}

// prettyJSON is serde_json::to_string_pretty of a jsonvalue value: two-space
// indentation, `": "` between a key and its value, and `[]` and `{}` for
// empty arrays and objects.
func prettyJSON(value any) string {
	compact, err := jsonvalue.Marshal(value)
	if err != nil {
		panic(fmt.Sprintf("JSON values are serializable: %v", err))
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, compact, "", "  "); err != nil {
		panic(fmt.Sprintf("JSON values are serializable: %v", err))
	}
	return pretty.String()
}

// EnglishDetails renders the tool output used by stored and agent-facing text.
func EnglishDetails(details []core.ToolDetail) []string {
	texts := make([]string, len(details))
	for i, d := range details {
		texts[i] = d.English()
	}
	return texts
}

// ToolContentDetails is the readable detail of a tool call's content: its
// text blocks and the output of the terminals it ran.
func ToolContentDetails(content []acp.ToolCallContent, terminalOutputs []core.TerminalOutputRecord, rawOutput json.RawMessage, status core.ToolStatus) []core.ToolDetail {
	terminalFinished := func(record *core.TerminalOutputRecord) bool {
		return !(status == core.ToolStatusPending || status == core.ToolStatusRunning) ||
			record.ExitCode != nil || record.Signal != nil
	}
	terminalDetail := func(record *core.TerminalOutputRecord) core.ToolDetail {
		if terminalFinished(record) {
			return TerminalOutputDetail(record)
		}
		d := core.ToolDetail{Text: record.Output.Text()}
		if record.Truncated {
			d.Words = l10n.Msg("output truncated")
		}
		return d
	}
	details := []core.ToolDetail{}
	var referenced []string
	for _, item := range content {
		var detail core.ToolDetail
		var ok bool
		switch {
		case item.Content != nil:
			detail.Text, ok = core.ContentBlockText(&item.Content.Content)
		case item.Diff != nil:
		// Kimi-style agents send a terminal reference and no textual copy
		// of the output, so the record hel captured is the only thing a
		// reader ever sees. Until the terminal is reaped there is none.
		case item.Terminal != nil:
			terminalID := string(item.Terminal.TerminalID)
			referenced = append(referenced, terminalID)
			ok = true
			found := false
			for i := range terminalOutputs {
				if terminalOutputs[i].TerminalID == terminalID {
					detail, found = terminalDetail(&terminalOutputs[i]), true
					break
				}
			}
			if !found && rawOutput != nil {
				detail, found = rawOutputTerminalDetail(rawOutput)
			}
			if !found {
				detail.Words = l10n.Msg("terminal %s", core.SanitizeTerminalLine(terminalID))
			}
		}
		if ok {
			details = append(details, detail)
		}
	}
	// Grok-style agents name the terminal on a mid-flight update and then
	// replace `content` wholesale without it, so the output hel captured has
	// nothing in the final call pointing at it. Show it rather than lose it.
	for i := range terminalOutputs {
		record := &terminalOutputs[i]
		if slices.Contains(referenced, record.TerminalID) {
			continue
		}
		output := core.SanitizeTerminalText(record.Output.Text())
		if output != "" && slices.ContainsFunc(details, func(d core.ToolDetail) bool { return d.English() == output }) {
			// Kimi sends the captured stdout as ordinary tool content and in
			// its raw result. Keep the exit summary without printing those
			// same bytes a second time in Raw mode.
			if terminalFinished(record) {
				details = append(details, core.ToolDetail{Words: terminalExitWords(record)})
			}
		} else {
			details = append(details, terminalDetail(record))
		}
	}
	return details
}

// Flat rows show the summary and terminal details. Use the same failure
// snippet before and after retention, unless a terminal already shows it.
func flatToolDetails(call *acp.ToolCall, terminals []core.TerminalOutputRecord, p *core.ToolCallPresentation) []core.ToolDetail {
	content := slices.DeleteFunc(slices.Clone(call.Content), func(item acp.ToolCallContent) bool {
		return item.Terminal == nil
	})
	status := toolCallStatus(call)
	details := ToolContentDetails(content, terminals, call.RawOutput, core.ToolStatusOf(status))
	failed := status == acp.ToolCallStatusFailed || (p.OutputIsError != nil && *p.OutputIsError)
	if !failed && p.OutputIsError == nil && !p.DetailTrimmed {
		failed = ToolOutputIsError(call, terminals)
	}
	if !failed {
		return details
	}
	if _, protected := HistoryToolName(call); protected {
		return details
	}
	diagnostic := p.ErrorSnippet
	if diagnostic == nil && !p.DetailTrimmed {
		diagnostic = settledToolErrorSnippet(call, terminals, true)
	}
	if diagnostic == nil && p.FirstErrorLine != nil {
		diagnostic = toolErrorSnippet(*p.FirstErrorLine)
	}
	if diagnostic == nil {
		return details
	}
	display := safeToolDiagnostic(*diagnostic, nil)
	if strings.TrimSpace(display) == "" {
		return details
	}

	matches := func(text string) bool {
		snippet, ok := ToolErrorSnippet(text)
		return ok && snippet == display
	}
	for _, detail := range details {
		source := detail.Text
		if core.VisibleTextBlank(source) {
			source = detail.English()
		}
		// Check a complete JSON envelope as well as diagnostics printed
		// after progress lines. Keep the terminal's exit words intact.
		if strings.Contains(source, "\n") && matches(source) {
			return details
		}
		for line := range strings.Lines(source) {
			if strings.TrimSpace(line) != "" && matches(line) {
				return details
			}
		}
	}
	return append(details, core.ToolDetail{Text: display})
}

// ToolErrorDetail reads a textual diagnostic from an ACP provider-specific
// `rawOutput.error`. Other raw output is deliberately not exposed here:
// successful result payloads can contain arbitrary data and belong to the
// tool-specific view. nil is none.
func ToolErrorDetail(rawOutput json.RawMessage) *string {
	if rawOutput == nil {
		return nil
	}
	value, err := jsonvalue.Parse(rawOutput)
	if err != nil {
		return nil
	}
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil
	}
	diagnostic, ok := object.Get("error")
	if !ok || diagnostic == nil {
		return nil
	}
	diagnostic = sanitizeJSONValueStrings(diagnostic)
	text := jsonValueText(diagnostic)
	if text == "" {
		return nil
	}
	return &text
}

// rawOutputTerminalDetail is the output codex reports for a terminal it ran
// itself. Codex names its own server-side terminal, which hel never opened
// and has no record for, and puts the text in `rawOutput`; reading it here
// keeps such a call from rendering as a bare terminal id.
func rawOutputTerminalDetail(rawOutput json.RawMessage) (core.ToolDetail, bool) {
	value, err := jsonvalue.Parse(rawOutput)
	if err != nil {
		return core.ToolDetail{}, false
	}
	output, ok := transcriptGetString(value, "formatted_output")
	if !ok {
		return core.ToolDetail{}, false
	}
	detail := core.ToolDetail{Text: output}
	if code, ok := jsonAsI64(jsonMember(value, "exit_code")); ok {
		detail.Words = exitedWords(code)
	}
	return detail, true
}

// jsonMember is serde_json's value.get(key) on a jsonvalue value: the
// member of an object, nil (absent) for anything else.
func jsonMember(value any, key string) any {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil
	}
	member, _ := object.Get(key)
	return member
}

// jsonAsI64 is serde_json's Value::as_i64: an integer that fits i64.
func jsonAsI64(value any) (int64, bool) {
	switch number := value.(type) {
	case int64:
		return number, true
	case uint64:
		if number <= math.MaxInt64 {
			return int64(number), true
		}
	}
	return 0, false
}

// TerminalOutputDetail is one terminal's output followed by how it ended.
func TerminalOutputDetail(record *core.TerminalOutputRecord) core.ToolDetail {
	return core.ToolDetail{Text: record.Output.Text(), Words: terminalExitWords(record)}
}

// InvalidToolCallWords labels a stored call that could not be decoded.
var InvalidToolCallWords = l10n.Msg("[invalid tool call]")

// exitedWords reports an exit code captured locally or supplied by a harness.
func exitedWords(code int64) l10n.Message { return l10n.Msg("exited %d", code) }

// terminalExitWords describes how a terminal ended and whether its output was truncated.
func terminalExitWords(record *core.TerminalOutputRecord) l10n.Message {
	var status l10n.Message
	switch {
	case record.Signal != nil:
		status = l10n.Msg("killed by %s", *record.Signal)
	case record.ExitCode != nil:
		status = exitedWords(int64(*record.ExitCode))
	default:
		status = l10n.Msg("exit status unavailable")
	}
	if record.Truncated {
		return l10n.Msg("%s · output truncated", status)
	}
	return status
}

func ToolDiffPaths(content []acp.ToolCallContent) []string {
	paths := []string{}
	for _, item := range content {
		if item.Kind == acp.ToolCallContentKindDiff && item.Diff != nil {
			paths = append(paths, item.Diff.Path)
		}
	}
	return paths
}

func toolLocationPaths(locations []acp.ToolCallLocation) []string {
	paths := make([]string, len(locations))
	for i, loc := range locations {
		paths[i] = loc.Path
	}
	return paths
}

func ToolLocationDetails(locations []acp.ToolCallLocation) []string {
	details := make([]string, 0, len(locations))
	for _, location := range locations {
		if location.Line != nil {
			details = append(details, fmt.Sprintf("%s:%d", location.Path, *location.Line))
		} else {
			details = append(details, location.Path)
		}
	}
	return details
}

// pushStreamedEntry appends streamed agent or thought text to the
// transcript, merging it into the entry it continues so a message arrives as
// one entry rather than one per chunk.
func pushStreamedEntry(entries *[]core.ChatEntry, seq uint64, recordedAtMs *int64, role core.ChatRole, messageID *string, text string) {
	text = core.SanitizeTerminalText(text)
	if count := len(*entries); count > 0 {
		last := &(*entries)[count-1]
		if last.Role == role && (role == core.ChatRoleThought || optionalStringEqual(last.MessageID, messageID)) {
			last.Touch(seq)
			if role == core.ChatRoleThought && !optionalStringEqual(last.MessageID, messageID) &&
				last.Text != "" && text != "" {
				last.Text = strings.TrimRight(last.Text, "\n") + "\n" + strings.TrimLeft(text, "\n")
			} else {
				last.Text += text
			}
			return
		}
	}
	entry := core.ChatEntryPlain(seq, role, text).WithRecordedAt(recordedAtMs)
	entry.MessageID = messageID
	*entries = append(*entries, entry)
}

// optionalStringEqual is Option<String> equality.
func optionalStringEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// chunkMessageID is a chunk's message ID as a string, nil when absent.
func chunkMessageID(id *acp.MessageId) *string {
	if id == nil {
		return nil
	}
	text := string(*id)
	return &text
}

// normalizedRaw is a raw JSON value as serde_json::Value holds and writes
// it: compact, members in order. nil stays nil.
func normalizedRaw(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	value, err := jsonvalue.Parse(raw)
	if err != nil {
		return raw
	}
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		return raw
	}
	return encoded
}

// ApplySessionUpdateToEntries applies the transcript-visible part of one ACP
// session update. Returns the update again (ok true) when it changes the
// session surface rather than the transcript, so the chat view handles those
// without decoding twice.
func ApplySessionUpdateToEntries(entries *[]core.ChatEntry, seq uint64, recordedAtMs *int64, update acp.SessionUpdate) (acp.SessionUpdate, bool) {
	switch {
	case update.AgentMessageChunk != nil:
		chunk := update.AgentMessageChunk
		if text, ok := core.ContentBlockText(&chunk.Content); ok {
			pushStreamedEntry(entries, seq, recordedAtMs, core.ChatRoleAgent, chunkMessageID(chunk.MessageID), text)
		}
	case update.AgentThoughtChunk != nil:
		chunk := update.AgentThoughtChunk
		if text, ok := core.ContentBlockText(&chunk.Content); ok {
			pushStreamedEntry(entries, seq, recordedAtMs, core.ChatRoleThought, chunkMessageID(chunk.MessageID), text)
		}
	// PromptAccepted is the canonical local user-message event. ACP user
	// chunks would duplicate it during replay.
	case update.UserMessageChunk != nil:
	case update.ToolCall != nil:
		call := update.ToolCall
		presentation := ToolCallPresentation(call)
		status := core.ToolStatusOf(toolCallStatus(call))
		toolCallID := string(call.ToolCallID)
		entry := core.ChatEntryTool(seq, call.Title, &toolCallID, status).WithRecordedAt(recordedAtMs)
		markToolEnd(&entry, recordedAtMs)
		summary := presentation.Summary
		entry.ToolSummary = &summary
		entry.ToolPresentation = &presentation
		entry.ToolInput = normalizedRaw(call.RawInput)
		entry.ToolError = ToolErrorDetail(call.RawOutput)
		entry.ToolContent = ToolContentDetails(call.Content, nil, call.RawOutput, status)
		entry.ToolDiffstats = ToolDiffPaths(call.Content)
		entry.ToolLocations = ToolLocationDetails(call.Locations)
		var callName *string
		if call.Name != nil {
			name := *call.Name
			callName = &name
		}
		entry.ToolUpdateState = core.ToolUpdateState{
			Name:          callName,
			LocationPaths: toolLocationPaths(call.Locations),
			OutputCommand: commandSource(call.RawOutput),
			TrackedOutput: true,
		}
		trackMjolnirOutput(&entry.ToolUpdateState, call.RawOutput, call.Content)
		*entries = append(*entries, entry)
	case update.ToolCallUpdate != nil:
		fields := update.ToolCallUpdate
		toolCallID := string(fields.ToolCallID)
		var entry *core.ChatEntry
		for i := len(*entries) - 1; i >= 0; i-- {
			candidate := &(*entries)[i]
			if candidate.Role == core.ChatRoleTool && candidate.ToolCallID != nil && *candidate.ToolCallID == toolCallID {
				entry = candidate
				break
			}
		}
		if entry == nil {
			return acp.SessionUpdate{}, false
		}
		entry.Touch(seq)
		presentationChanged := entry.ToolPresentation == nil || entry.ToolSummary == nil
		rawInput, rawOutput := fields.RawInput, fields.RawOutput
		if rawInput != nil {
			entry.ToolInput = normalizedRaw(rawInput)
			presentationChanged = true
		}
		if rawOutput != nil {
			entry.ToolError = ToolErrorDetail(rawOutput)
			oldOut := entry.ToolUpdateState.OutputCommand
			entry.ToolUpdateState.OutputCommand = commandSource(rawOutput)
			if oldOut != nil || entry.ToolUpdateState.OutputCommand != nil {
				presentationChanged = true
			}
		}
		if fields.Title != nil {
			nextTitle := core.SanitizeTerminalText(*fields.Title)
			if nextTitle != entry.Text {
				entry.Text = nextTitle
				presentationChanged = true
			}
		}
		if fields.Kind != nil && (entry.ToolPresentation == nil || *fields.Kind != entry.ToolPresentation.ToolKind) {
			presentationChanged = true
		}
		statusFailedChanged := false
		if fields.Status != nil {
			prevFailed := entry.ToolStatus != nil && *entry.ToolStatus == core.ToolStatusFailed
			status := core.ToolStatusOf(*fields.Status)
			statusFailedChanged = (status == core.ToolStatusFailed) != prevFailed
			entry.ToolStatus = &status
			markToolEnd(entry, recordedAtMs)
		}
		if fields.Content != nil {
			status := core.ToolStatusPending
			if entry.ToolStatus != nil {
				status = *entry.ToolStatus
			}
			entry.ToolContent = ToolContentDetails(fields.Content, nil, rawOutput, status)
			nextDiffs := ToolDiffPaths(fields.Content)
			if !slices.Equal(entry.ToolDiffstats, nextDiffs) {
				presentationChanged = true
			}
			entry.ToolDiffstats = nextDiffs
		}
		if fields.Locations != nil {
			entry.ToolLocations = ToolLocationDetails(fields.Locations)
			nextPaths := toolLocationPaths(fields.Locations)
			if !slices.Equal(entry.ToolUpdateState.LocationPaths, nextPaths) {
				presentationChanged = true
			}
			entry.ToolUpdateState.LocationPaths = nextPaths
		}
		if fields.Name != nil {
			if stringValue(fields.Name) != stringValue(entry.ToolUpdateState.Name) {
				presentationChanged = true
			}
			name := *fields.Name
			entry.ToolUpdateState.Name = &name
		}
		if trackMjolnirOutput(&entry.ToolUpdateState, rawOutput, fields.Content) || statusFailedChanged {
			identity := &acp.ToolCall{Name: entry.ToolUpdateState.Name, Title: entry.Text, RawInput: entry.ToolInput}
			presentationChanged = presentationChanged || callUsesMjolnirOutput(identity)
		}
		if presentationChanged {
			failed := entry.ToolStatus != nil && *entry.ToolStatus == core.ToolStatusFailed
			presentation := updateToolCallPresentation(entry.ToolPresentation, entry.Text, fields.Kind, rawInput, rawOutput, fields.Content, failed, entry.ToolUpdateState, entry.ToolInput, entry.ToolDiffstats)
			summary := presentation.Summary
			entry.ToolSummary = &summary
			entry.ToolPresentation = &presentation
		}
	case update.Plan != nil:
		lines := make([]core.PlanLine, len(update.Plan.Entries))
		for i, entry := range update.Plan.Entries {
			lines[i] = core.PlanLine{Text: core.SanitizeTerminalText(entry.Content), Status: core.PlanStatusOf(entry.Status)}
		}
		// Turn order, not authorship: a plan made after any prompt,
		// including one Mjolnir submitted, belongs below that prompt.
		var latestUserSeq uint64
		for i := len(*entries) - 1; i >= 0; i-- {
			if (*entries)[i].Role == core.ChatRoleUser {
				latestUserSeq = (*entries)[i].Seq
				break
			}
		}
		for i := len(*entries) - 1; i >= 0; i-- {
			entry := &(*entries)[i]
			if entry.Role == core.ChatRolePlan && entry.Seq > latestUserSeq {
				entry.Touch(seq)
				entry.Plan = lines
				return acp.SessionUpdate{}, false
			}
		}
		*entries = append(*entries, core.ChatEntryPlan(seq, lines))
	default:
		return update, true
	}
	return acp.SessionUpdate{}, false
}

// markToolEnd records when a tool call finished, the time of the event that
// finished it.
func markToolEnd(entry *core.ChatEntry, recordedAtMs *int64) {
	entry.ToolEndedAtMs = nil
	if entry.ToolStatus != nil && (*entry.ToolStatus == core.ToolStatusCompleted || *entry.ToolStatus == core.ToolStatusFailed) {
		entry.ToolEndedAtMs = recordedAtMs
	}
}

// warningLine is the conversation line of a warning: the sentence it holds in
// pieces, or the English text of one recorded without them.
func warningLine(message string, words *l10n.Message) l10n.Message {
	return l10n.Msg("warning: %s", sentenceArg(message, words))
}

// sentenceArg is a sentence an observation holds, as the argument of the line
// that quotes it: in pieces, or the English text of one recorded without them.
func sentenceArg(message string, words *l10n.Message) any {
	if words == nil || words.IsZero() {
		return message
	}
	return *words
}

// ApplyRuntimeEventToEntries applies the transcript-visible part of one
// persisted runtime event. Returns the event again when it only configures
// the session surface, which is the chat view's business rather than the
// transcript's; nil when the transcript took it.
func ApplyRuntimeEventToEntries(entries *[]core.ChatEntry, seq uint64, recordedAtMs *int64, runtime core.RuntimeEvent) core.RuntimeEvent {
	switch event := runtime.(type) {
	case core.RuntimeEventSessionUpdate:
		// Rust decodes the stable v1 SessionUpdate, so an update only the
		// unstable schema knows is invalid here as it is there. Since schema
		// crate 1.20 that is only cursor_update and prompt_suggestions_update:
		// plan_update, plan_removed, subagent_update, session_message and
		// session_message_chunk are stable.
		var stable schema.SessionUpdate
		if err := json.Unmarshal(event.Update, &stable); err != nil {
			slog.Debug("ignoring invalid ACP session update", "error", err)
			return nil
		}
		var parsed acp.SessionUpdate
		if err := json.Unmarshal(event.Update, &parsed); err != nil {
			slog.Debug("ignoring invalid ACP session update", "error", err)
			return nil
		}
		if _, ok := ApplySessionUpdateToEntries(entries, seq, recordedAtMs, parsed); ok {
			return event
		}
		return nil
	case core.RuntimeEventWarning:
		*entries = append(*entries, core.ChatEntryWorded(seq, core.ChatRoleSystem, warningLine(event.Message, event.Words)))
		return nil
	case core.RuntimeEventSessionFault:
		*entries = append(*entries, core.ChatEntryWorded(seq, core.ChatRoleSystem, warningLine(event.Message, nil)))
		return nil
	case core.RuntimeEventConfigApplied:
		*entries = append(*entries, core.ChatEntryWorded(seq, core.ChatRoleSystem, l10n.Msg("%s set to %s", event.Key, event.Value)))
		return nil
	case core.RuntimeEventSessionStarted:
		if !event.Resumed {
			*entries = append(*entries, core.ChatEntryWorded(seq, core.ChatRoleSystem, l10n.Msg("harness session started")))
		}
		return nil
	case core.RuntimeEventElicitationResolved:
		if event.Action == core.OperatorAwayAction {
			return nil
		}
		if event.Reply != nil {
			entry := core.ChatEntryPlain(seq, core.ChatRoleUser, *event.Reply).WithRecordedAt(recordedAtMs)
			if event.Words != nil && event.Words.English() == *event.Reply {
				entry.Words = event.Words
			}
			messageID := core.ElicitationReplyItemID(seq, event.Action)
			entry.MessageID = &messageID
			*entries = append(*entries, entry)
			return nil
		}
	default:
	}
	return runtime
}

// TranscriptItemText is one transcript item flattened to text, as data: the
// text the agent, the user or a tool wrote stays exactly as written, escape
// sequences and controls included. The transcript API serves it to agents,
// so it is English. Code that draws an item, and the history index, read
// TranscriptItemDrawnText instead.
//
// A caller that wants the structure reads the body itself; this is the plain
// reading, built from the same flatteners every other surface uses so that a
// tool call reads as the command it ran rather than as JSON.
func TranscriptItemText(item *core.TranscriptItem) string {
	return TranscriptItemTextWithOutputs(item, core.TerminalOutputsOf([]core.TranscriptItem{*item}))
}

// TranscriptItemTextWithOutputs is TranscriptItemText for a tool item whose
// terminal outputs are recorded in other items.
func TranscriptItemTextWithOutputs(item *core.TranscriptItem, outputs *core.TerminalOutputs[core.TerminalOutputRecord]) string {
	return transcriptItemText(item, outputs, l10n.For(l10n.English))
}

// TranscriptItemDrawnText is TranscriptItemText as a terminal or the web
// viewer draws it: SanitizeTerminalText removes escape sequences and
// controls. The history index stores it, so redaction and full-text search
// see what a reader sees.
func TranscriptItemDrawnText(item *core.TranscriptItem) string {
	return core.SanitizeTerminalText(TranscriptItemText(item))
}

// TranscriptItemDrawnTextIn is TranscriptItemDrawnText as a person who reads
// l's language is shown it: what Mjolnir wrote itself is worded in l.
func TranscriptItemDrawnTextIn(item *core.TranscriptItem, l l10n.Localizer) string {
	if words := core.TranscriptBodyWords(item.Body); words != nil {
		return core.SanitizeTerminalText(words.In(l))
	}
	return core.SanitizeTerminalText(transcriptItemText(item, core.TerminalOutputsOf([]core.TranscriptItem{*item}), l))
}

// receivedMessageText is a received message under its sender's label, which is
// worded in l; the message is the sender's own text.
func receivedMessageText(event *core.MailboxEvent, l l10n.Localizer) string {
	text, ok := event.MessageText()
	if !ok {
		panic("message entry metadata")
	}
	return event.MessageLabel().In(l) + "\n\n" + text
}

// planText is a plan, one step a line under its state, which is worded in l;
// the steps are the agent's own text.
func planText(body core.TranscriptBodyPlan, l l10n.Localizer) string {
	var plan acp.Plan
	if err := json.Unmarshal(body.Plan, &plan); err != nil {
		return ""
	}
	lines := make([]string, len(plan.Entries))
	for i, entry := range plan.Entries {
		var status string
		switch core.PlanStatusOf(entry.Status) {
		case core.PlanStatusPending:
			status = l.Tc("plan step", "pending")
		case core.PlanStatusRunning:
			status = l.Tc("plan step", "running")
		case core.PlanStatusCompleted:
			status = l.Tc("plan step", "completed")
		}
		lines[i] = fmt.Sprintf("[%s] %s", status, entry.Content)
	}
	return strings.Join(lines, "\n")
}

// transcriptItemText is the one flattening of an item, as data: it keeps
// everything as written, and TranscriptItemDrawnText sanitizes the result.
// Mjolnir's own words follow written text only after a line break, which
// ends any escape sequence the text leaves open, so sanitizing the joined
// text cannot swallow them.
func transcriptItemText(item *core.TranscriptItem, outputs *core.TerminalOutputs[core.TerminalOutputRecord], l l10n.Localizer) string {
	switch body := item.Body.(type) {
	case core.TranscriptBodyUser:
		return core.MaterializedContentText(body.Content)
	case core.TranscriptBodyMessage:
		return receivedMessageText(body.Event, l)
	case core.TranscriptBodyAgent:
		return core.MaterializedChunksText(body.Chunks)
	case core.TranscriptBodyThought:
		return core.MaterializedChunksText(body.Chunks)
	case core.TranscriptBodyTool:
		call, err := body.Call.Decode()
		if err != nil {
			return InvalidToolCallWords.In(l)
		}
		terminals := outputs.ForTool(item.StableID)
		presentation := MaterializedToolCallPresentationWithTerminals(body.Presentation, &call, terminals)
		text := presentation.Summary
		if core.VisibleTextBlank(text) {
			text = call.Title
		}
		for _, detail := range flatToolDetails(&call, terminals, &presentation) {
			if line := detail.Message().In(l); line != "" {
				text += "\n" + line
			}
		}
		return text
	case core.TranscriptBodyTerminalOutput:
		if outputs.ShownUnderTool(body.Record.TerminalID) {
			return ""
		}
		return TerminalOutputDetail(&body.Record).Message().In(l)
	case core.TranscriptBodyPlan:
		return planText(body, l)
	case core.TranscriptBodyPlanProposal:
		return body.Plan
	case core.TranscriptBodySystem:
		return body.Text
	}
	panic(fmt.Sprintf("unknown transcript body %T", item.Body))
}

func computeToolDiffstats(content []acp.ToolCallContent) []string {
	diffstats := []string{}
	for _, item := range content {
		if item.Kind == acp.ToolCallContentKindDiff && item.Diff != nil {
			diffstats = append(diffstats, formatDiffstat(item.Diff))
		}
	}
	return diffstats
}

// MaterializedToolDiffstats is the diffstat of a finished tool item; ok is
// false for other items, unfinished calls, and calls without diffs.
func MaterializedToolDiffstats(item *core.TranscriptItem) ([]string, bool) {
	body, ok := item.Body.(core.TranscriptBodyTool)
	if !ok {
		return nil, false
	}
	call, err := body.Call.Decode()
	if err != nil {
		slog.Warn("could not decode a stored tool call while reading diff summary",
			"stable_id", item.StableID, "error", err)
		return nil, false
	}
	switch core.ToolStatusOf(toolCallStatus(&call)) {
	case core.ToolStatusCompleted, core.ToolStatusFailed:
	default:
		return nil, false
	}
	diffstats := computeToolDiffstats(call.Content)
	if len(diffstats) == 0 {
		return nil, false
	}
	return diffstats, true
}

// formatDiffstat: a diff recorded since `diff` landed already carries its
// counts, so this is a lookup. An older record still holds both file copies
// and is diffed here on demand. core.PatchOf takes the stable schema's Diff.
func formatDiffstat(diff *acp.Diff) string {
	patch := core.PatchOf(&schema.Diff{Path: diff.Path, OldText: diff.OldText, NewText: diff.NewText, Meta: diff.Meta})
	return fmt.Sprintf("%s  +%d −%d", diff.Path, patch.Insertions, patch.Deletions)
}

// rustLines is Rust's str::lines: lines split at `\n`, a `\r` before the
// `\n` removed, and no final empty line after a trailing newline.
func rustLines(text string) []string {
	var lines []string
	for text != "" {
		line, rest, terminated := strings.Cut(text, "\n")
		if terminated {
			line = strings.TrimSuffix(line, "\r")
		}
		lines = append(lines, line)
		text = rest
	}
	return lines
}

// HistoryToolName resolves structured MCP names before considering a title.
func HistoryToolName(call *acp.ToolCall) (string, bool) {
	if tool, protected := ResolveMjolnirMCPCall(call); tool.Tool != "" {
		return tool.Tool, protected
	}
	for _, s := range []string{stringValue(call.Name), call.Title} {
		if token, _, _, ok := core.ToolTitleToken(s); ok && core.IsToolNameToken(token) {
			if i := strings.LastIndex(token, "__"); i >= 0 {
				token = token[i+2:]
			}
			return token, false
		}
	}
	return string(toolCallKind(call)), false
}
