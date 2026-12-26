package transcript

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	acp "github.com/BrokkAi/acp-go/schema/unstable"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ResolveMjolnirMCPCall determines the tool identity and protection status from
// rawInput envelope, structured Name, and Title. Protection is the union of all
// sources; a malformed envelope tool field still establishes server privacy.
func ResolveMjolnirMCPCall(call *acp.ToolCall) (core.MjolnirMCPTool, bool) {
	var envelope struct {
		Server string `json:"server"`
		Tool   any    `json:"tool"`
	}
	var envTool core.MjolnirMCPTool
	var envProtected bool
	if len(call.RawInput) > 0 && json.Unmarshal(call.RawInput, &envelope) == nil && envelope.Server != "" {
		envTool, envProtected = core.ProtectedMjolnirMCPInput(map[string]any{"server": envelope.Server, "tool": envelope.Tool})
	}
	titleTool, titleProtected := resolveProtectedTitle(stringValue(call.Name), call.Title)
	if envProtected || titleProtected {
		switch {
		case envProtected && envTool.Tool != "unknown":
			return envTool, true
		case titleProtected && titleTool.Tool != "unknown" && (!envProtected || titleTool.Server == envTool.Server):
			return titleTool, true
		case envProtected:
			return envTool, true
		default:
			return titleTool, true
		}
	}
	if envelope.Server != "" {
		if toolStr, ok := envelope.Tool.(string); ok && core.IsToolNameToken(toolStr) {
			return core.MjolnirMCPTool{Server: envelope.Server, Tool: toolStr}, false
		}
	}
	return titleTool, false
}

func resolveProtectedTitle(name, title string) (core.MjolnirMCPTool, bool) {
	var unprotected core.MjolnirMCPTool
	for _, s := range []string{name, title} {
		if t, _, ok := core.ParseMjolnirMCPToolTitle(s); ok {
			if core.IsProtectedMjolnirMCPServer(t.Server) {
				return t, true
			}
			if unprotected.Tool == "" {
				unprotected = t
			}
			continue
		}
		if core.IsProtectedMjolnirMCPToolName(s) {
			return core.MjolnirMCPTool{Server: core.SubagentMCPServer, Tool: "unknown"}, true
		}
	}
	return unprotected, false
}

func mjolnirRawArgs(raw json.RawMessage) map[string]any {
	var input map[string]any
	if json.Unmarshal(raw, &input) != nil {
		return nil
	}
	if srv, ok := input["server"].(string); ok && srv != "" && !core.IsProtectedMjolnirMCPServer(srv) {
		return nil
	}
	args, _ := core.UnwrapMjolnirMCPArguments(input).(map[string]any)
	return args
}

func mjToolPresentation(call *acp.ToolCall, tool core.MjolnirMCPTool, previous *core.ToolCallPresentation) core.ToolCallPresentation {
	kind := toolCallKind(call)
	verb := "mj_unknown"
	if tool.Tool != "" && safeShortToken(tool.Tool, 64) == tool.Tool {
		verb = tool.DisplayName()
	}
	// A summary read from the result outlives updates that carry none, such
	// as a status or title change.
	if mjToolUsesOutput(tool) && toolCallStatus(call) != acp.ToolCallStatusFailed &&
		call.RawOutput == nil && len(call.Content) == 0 && previous != nil &&
		previous.SourceKind == core.ToolSummarySourceKindRawOutput && strings.HasPrefix(previous.Summary, verb+" ") {
		kept := *previous
		kept.ToolKind = kind
		return kept
	}
	if call.RawInput == nil && previous != nil && previous.SourceKind == core.ToolSummarySourceKindRawInput && strings.HasPrefix(previous.Summary, verb+" ") {
		kept := *previous
		kept.ToolKind = kind
		return kept
	}
	p := core.ToolCallPresentation{Summary: verb, Source: core.NewPackedText(verb), SourceKind: core.ToolSummarySourceKindTitle, ToolKind: kind, SummaryVersion: ToolSummaryVersion}
	var source string
	target := mjolnirOutputTarget(call, tool)
	fromOutput := target != ""
	if !fromOutput {
		target, source = mjolnirToolTarget(tool, mjolnirRawArgs(call.RawInput))
	}
	if target != "" {
		if utf8.RuneCountInString(target) > commandPreviewLimit {
			target = string([]rune(target)[:commandPreviewLimit-1]) + "…"
		}
		if _, secret := redactCommand(target); secret {
			target = ""
		}
	}
	if target != "" {
		p.Summary += " " + target
		if source == "" {
			source = target
		}
		p.Source = core.NewPackedText(boundSummarySource(verb + " " + OneLine(core.SanitizeTerminalText(source), commandPreviewLimit)))
		p.SourceKind = core.ToolSummarySourceKindRawInput
		if fromOutput {
			p.SourceKind = core.ToolSummarySourceKindRawOutput
		}
	}
	return p
}

// mjToolUsesOutput is whether a tool's summary names what its result
// reports, so its presentation is rebuilt when the result arrives.
func mjToolUsesOutput(tool core.MjolnirMCPTool) bool {
	switch tool.CanonicalTitle() {
	case "mj-agents.send_message", "mj-util.gh_subscribe":
		return true
	}
	return false
}

func callUsesOutput(call *acp.ToolCall) bool {
	tool, protected := ResolveMjolnirMCPCall(call)
	if protected {
		return mjToolUsesOutput(tool)
	}
	if toolCallKind(call) != acp.ToolKindExecute {
		return false
	}
	_, _, _, _, ok := ghSingleItemCommand(commandSource(call.RawInput))
	return ok
}

// callContentTexts is the text blocks of a call's content, the place some
// harnesses deliver an MCP result instead of rawOutput.
func callContentTexts(content []acp.ToolCallContent) []string {
	var texts []string
	for i := range content {
		if content[i].Content == nil {
			continue
		}
		if text, ok := core.ContentBlockText(&content[i].Content.Content); ok {
			texts = append(texts, text)
		}
	}
	return texts
}

func toolContentTextsEqual(a, b []acp.ToolCallContent) bool {
	return slices.Equal(callContentTexts(a), callContentTexts(b))
}

// mjolnirOutputTarget is the summary target a tool's result gives, empty
// when it gives none and the call's input is read instead.
func mjolnirOutputTarget(call *acp.ToolCall, tool core.MjolnirMCPTool) string {
	if !mjToolUsesOutput(tool) || toolCallStatus(call) == acp.ToolCallStatusFailed {
		return ""
	}
	objects := core.UnwrapMCPResultObjects(call.RawOutput, callContentTexts(call.Content))
	switch tool.CanonicalTitle() {
	case "mj-agents.send_message":
		return sendMessageOutputTarget(objects, nil)
	case "mj-util.gh_subscribe":
		return ghSubscribeOutputTarget(objects)
	}
	return ""
}

func ghSubscribeOutputTarget(objects []map[string]any) string {
	for _, obj := range objects {
		n := ghJSONNumber(obj["number"])
		title, _ := obj["title"].(string)
		if title = safeLabel(title, 80); n > 0 && title != "" {
			return core.FormatGithubItemTitle(nil, n, title, 80)
		}
	}
	return ""
}

// ResolveSendMessagePresentation refreshes recipient names while the full call is available.
func ResolveSendMessagePresentation(body *core.TranscriptBody, resolve func(idOrPrefix string) string) {
	if body == nil || resolve == nil {
		return
	}
	tool, ok := (*body).(core.TranscriptBodyTool)
	if !ok || tool.Presentation == nil || tool.Presentation.DetailTrimmed {
		return
	}
	call, err := tool.Call.Decode()
	if err != nil {
		return
	}
	mcpTool, protected := ResolveMjolnirMCPCall(&call)
	if !protected || mcpTool.CanonicalTitle() != "mj-agents.send_message" {
		return
	}
	target, fromOutput := resolveSendMessageTarget(&call, resolve)
	if _, secret := redactCommand(target); secret || target == "" {
		return
	}
	if utf8.RuneCountInString(target) > commandPreviewLimit {
		target = string([]rune(target)[:commandPreviewLimit-1]) + "…"
	}
	p := *tool.Presentation
	p.Summary = mcpTool.DisplayName() + " " + target
	p.SummaryVersion = ToolSummaryVersion
	if fromOutput {
		p.SourceKind = core.ToolSummarySourceKindRawOutput
	} else if p.SourceKind == core.ToolSummarySourceKindTitle {
		p.SourceKind = core.ToolSummarySourceKindRawInput
	}
	if p.OutputLineCount == nil {
		p.Source = core.NewPackedText(boundSummarySource(p.Summary))
	}
	tool.Presentation = &p
	*body = tool
}

func resolveSendMessageTarget(call *acp.ToolCall, resolve func(string) string) (string, bool) {
	if toolCallStatus(call) != acp.ToolCallStatusFailed {
		objects := core.UnwrapMCPResultObjects(call.RawOutput, callContentTexts(call.Content))
		if target := sendMessageOutputTarget(objects, resolve); target != "" {
			return target, true
		}
	}
	args := mjolnirRawArgs(call.RawInput)
	if id, _ := args["session_id"].(string); id != "" {
		if name := safeLabel(resolve(id), 64); name != "" {
			return name, false
		}
	}
	ids, _ := args["session_ids"].([]any)
	return recipientNames(ids, false, resolve), false
}

func recipientTitle(id string, entry map[string]any, limit int, resolve func(string) string) string {
	if id != "" && resolve != nil {
		if name := safeLabel(resolve(id), limit); name != "" {
			return name
		}
	}
	title, _ := entry["session_title"].(string)
	return safeLabel(title, limit)
}

func recipientID(entry map[string]any) string {
	id, _ := entry["session_id"].(string)
	if id == "" {
		id, _ = entry["child_session_id"].(string)
	}
	return id
}

func sendMessageOutputTarget(objects []map[string]any, resolve func(string) string) string {
	for _, object := range objects {
		if name := recipientTitle(recipientID(object), object, 64, resolve); name != "" {
			return name
		}
		results, _ := object["results"].([]any)
		if names := recipientNames(results, true, resolve); names != "" {
			return names
		}
	}
	return ""
}

// Input batches contain ids. Result batches contain recipient objects.
func recipientNames(items []any, results bool, resolve func(string) string) string {
	var names []string
	titled := false
	for _, item := range items {
		var entry map[string]any
		id, _ := item.(string)
		if results {
			entry, _ = item.(map[string]any)
			id = recipientID(entry)
			if id == "" {
				id, _ = entry["recipient"].(string)
			}
		}
		name := recipientTitle(id, entry, 48, resolve)
		if name != "" {
			titled = true
		} else {
			name, _ = shortSessionID(id)
		}
		if name != "" {
			names = append(names, name)
		}
	}
	if titled {
		return formatRecipientList(names)
	}
	return ""
}

// formatRecipientList shows the first two names and counts the rest.
func formatRecipientList(names []string) string {
	if len(names) <= 2 {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:2], ", ") + fmt.Sprintf(" +%d", len(names)-2)
}

// SafeSessionTitle is a session title fit for a summary: one line of at
// most n characters, empty when it holds a secret.
func SafeSessionTitle(title string, n int) string { return safeLabel(title, n) }

func safeLabel(s string, n int) string {
	s = core.SanitizeTerminalText(strings.TrimSpace(s))
	if _, secret := redactCommand(s); secret {
		return ""
	}
	return OneLine(s, n)
}

func safeShortToken(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > n || strings.ContainsFunc(s, unicode.IsSpace) || strings.ContainsFunc(s, unicode.IsControl) || core.SanitizeTerminalText(s) != s {
		return ""
	}
	return safeLabel(s, n)
}

var hexID = regexp.MustCompile("^[0-9a-fA-F]+$")

func shortSessionID(raw string) (string, bool) {
	s := safeShortToken(raw, 128)
	if len(s) >= 12 && (hexID.MatchString(s) || s[8] == '-' && hexID.MatchString(s[:8])) {
		return s[:8], true
	}
	if utf8.RuneCountInString(s) > 24 {
		return "", false
	}
	return s, s != ""
}

func shortCommit(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 12 && hexID.MatchString(s) {
		return s[:8]
	}
	return safeShortToken(s, 32)
}

func shortDecisionID(s string) string {
	s = strings.TrimSpace(s)
	if id, ok := strings.CutPrefix(s, "dec_"); ok && len(id) >= 12 && hexID.MatchString(id) {
		return s[:12]
	}
	return safeShortToken(s, 24)
}

func safeGitHubTarget(s string) string {
	ref, ok := core.ParseGithubSubscribeTarget(s)
	if !ok || ref.Number > math.MaxInt64 {
		return ""
	}
	formatted := "#" + strconv.FormatUint(ref.Number, 10)
	if ref.Owner != nil && ref.Repo != nil {
		if len(*ref.Owner) > 39 || len(*ref.Repo) > 100 {
			return ""
		}
		formatted = *ref.Owner + "/" + *ref.Repo + formatted
	}
	return safeShortToken(formatted, 160)
}

func mjolnirToolTarget(tool core.MjolnirMCPTool, args map[string]any) (target, source string) {
	get := func(key string) string { s, _ := args[key].(string); return s }
	path := func(key string) (string, string) {
		s := get(key)
		b, _ := summaryFileName(s)
		return b, s
	}
	ids := func() string {
		values, _ := args["session_ids"].([]any)
		var list []string
		for _, v := range values {
			s, _ := v.(string)
			if id, ok := shortSessionID(s); ok {
				list = append(list, id)
			}
		}
		return strings.Join(formatFileList(list, false), " ")
	}
	switch tool.CanonicalTitle() {
	case "mj-agents.read_remote", "mj-agents.fetch":
		if args["encoded"] == true {
			break
		}
		return path("path")
	case "mj-agents.spawn_worker", "mj-agents.spawn_orchestrator":
		target = safeLabel(get("task_name"), 64)
	case "mj-agents.send_message":
		if target, _ = shortSessionID(get("session_id")); target == "" {
			target = ids()
		}
	case "mj-agents.close", "mj-agents.list_agents":
		if target, _ = shortSessionID(get("child_session_id")); target == "" && tool.Tool == "list_agents" {
			target = safeShortToken(get("target"), 32)
		}
	case "mj-agents.append_decision_context", "mj-agents.withdraw_decision":
		target = shortDecisionID(get("decision_id"))
	case "mj-agents.propose_decision":
		return path("review_root")
	case "mj-review.request_review":
		values, _ := args["paths"].([]any)
		seen := map[string]bool{}
		var files []string
		for _, v := range values {
			s, _ := v.(string)
			if b, ok := summaryFileName(s); ok && !seen[s] {
				seen[s] = true
				files = append(files, b)
				source = s
			}
		}
		target = strings.Join(formatFileList(files, false), " ")
		if len(files) != 1 {
			source = target
		}
	case "mj-review.override_review":
		return path("path")
	case "mj-review.set_baseline":
		base, _ := summaryFileName(get("path"))
		target = strings.TrimSpace(base + " " + shortCommit(get("commit")))
	case "mj-util.web_fetch":
		if u, err := url.Parse(get("url")); err == nil && (u.Scheme == "https" || u.Scheme == "http") {
			target = safeShortToken(u.Hostname(), 128)
		}
	case "mj-util.monitor":
		if cmd := get("command"); cmd != "" && len(cmd) <= toolSummarySourceBytes {
			if _, secret := redactCommand(cmd); !secret {
				if summary, ok := summarizeShell(cmd, 0); ok &&
					utf8.RuneCountInString(summary) <= commandPreviewLimit &&
					!strings.Contains(summary, "://") {
					target = safeLabel(summary, commandPreviewLimit)
				}
			}
		}
	case "mj-util.monitor_stop":
		target = safeShortToken(get("task_id"), 32)
	case "mj-util.gh_subscribe":
		target = safeGitHubTarget(get("target"))
	case "mj-util.gh_unsubscribe":
		target = safeShortToken(get("subscription_id"), 32)
	case "mj-util.cron_delete":
		target = safeShortToken(get("id"), 32)
	case "mj-memory.read_session":
		target, _ = shortSessionID(get("session_id"))
	case "mj-memory.list_sessions":
		if base, s := path("project"); base != "" {
			return base, s
		}
		target = safeShortToken(get("harness"), 32)
	case "mj-memory.list_actions", "mj-memory.summarize_actions", "mj-memory.search_history":
		if tool.Tool != "search_history" {
			target = safeShortToken(get("tool"), 48)
		}
		if target == "" && tool.Tool == "summarize_actions" {
			target = safeShortToken(get("group_by"), 32)
		}
		if target == "" {
			if base, s := path("project"); base != "" {
				return base, s
			}
			if tool.Tool != "summarize_actions" {
				target = ids()
			}
		}
	}
	return target, source
}
