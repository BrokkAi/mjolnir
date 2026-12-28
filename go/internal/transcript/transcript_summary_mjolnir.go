package transcript

import (
	"bytes"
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

func mjToolPresentation(call *acp.ToolCall, tool core.MjolnirMCPTool, previous *core.ToolCallPresentation, state core.ToolUpdateState) core.ToolCallPresentation {
	kind := toolCallKind(call)
	verb := "mj_unknown"
	if tool.Tool != "" && safeShortToken(tool.Tool, 64) == tool.Tool {
		verb = tool.DisplayName()
	}
	// A summary read from the result outlives partial updates that carry no
	// output when the caller does not track per-channel output state.
	if mjToolUsesOutput(tool) && !state.TrackedOutput && toolCallStatus(call) != acp.ToolCallStatusFailed &&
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
	var target string
	if mjToolUsesOutput(tool) && toolCallStatus(call) != acp.ToolCallStatusFailed {
		if state.TrackedOutput {
			target = state.OutputTarget
			if target == "" {
				target = state.ContentTarget
			}
		} else {
			target = mjolnirOutputTargetFor(call.RawOutput, call.Content, tool)
		}
	}
	fromOutput := target != ""
	if fromOutput && tool.CanonicalTitle() == "mj-util.gh_subscribe" && strings.HasPrefix(target, "#") {
		if rawTarget, _ := mjolnirRawArgs(call.RawInput)["target"].(string); rawTarget != "" {
			if repo, num, ok := safeGitHubInputRepo(rawTarget); ok && strings.HasPrefix(target, "#"+strconv.FormatUint(num, 10)+" ") {
				target = repo + target
			}
		}
	}
	if !fromOutput {
		target, source = mjolnirToolTarget(tool, mjolnirRawArgs(call.RawInput))
	}
	return finishMjSummary(p, verb, target, source, fromOutput)
}

func finishMjSummary(p core.ToolCallPresentation, verb, target, source string, fromOutput bool) core.ToolCallPresentation {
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

func callUsesMjolnirOutput(call *acp.ToolCall) bool {
	tool, protected := ResolveMjolnirMCPCall(call)
	return protected && mjToolUsesOutput(tool)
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

// mjolnirOutputTargetFor is the summary target a tool's rawOutput or content
// gives, empty when it gives none and the call's input is read instead.
func mjolnirOutputTargetFor(rawOutput json.RawMessage, content []acp.ToolCallContent, tool core.MjolnirMCPTool) string {
	if !mjToolUsesOutput(tool) {
		return ""
	}
	objects := core.UnwrapMCPResultObjects(rawOutput, callContentTexts(content))
	switch tool.CanonicalTitle() {
	case "mj-agents.send_message":
		recipients := messageRecipients(objects, nil, false)
		target, _ := formatMessageRecipients(recipients, nil)
		return target
	case "mj-util.gh_subscribe":
		return ghSubscribeOutputTarget(objects)
	}
	return ""
}

func ghJSONNumber(value any) uint64 {
	n, _ := value.(float64)
	if n >= 1 && n == math.Trunc(n) && n < 1<<63 {
		return uint64(n)
	}
	return 0
}

func safeGitHubRepo(owner, repo string) string {
	owner, repo = strings.TrimSpace(owner), strings.TrimSpace(repo)
	if owner == "" || repo == "" || len(owner) > 39 || len(repo) > 100 {
		return ""
	}
	ref, ok := core.ParseGithubSubscribeTarget(owner + "/" + repo + "#1")
	if !ok || ref.Owner == nil || ref.Repo == nil {
		return ""
	}
	return safeShortToken(*ref.Owner+"/"+*ref.Repo, 140)
}

func safeGitHubInputRepo(rawTarget string) (string, uint64, bool) {
	ref, ok := core.ParseGithubSubscribeTarget(rawTarget)
	if !ok || ref.Number == 0 || ref.Number > math.MaxInt64 || ref.Owner == nil || ref.Repo == nil {
		return "", 0, false
	}
	repo := safeGitHubRepo(*ref.Owner, *ref.Repo)
	return repo, ref.Number, repo != ""
}

func ghSubscribeOutputTarget(objects []map[string]any) string {
	for _, obj := range objects {
		n := ghJSONNumber(obj["number"])
		title, _ := obj["title"].(string)
		if title = safeLabel(title, 80); n > 0 && title != "" {
			owner, _ := obj["owner"].(string)
			repo, _ := obj["repo"].(string)
			var repoPtr *string
			if qualified := safeGitHubRepo(owner, repo); qualified != "" {
				repoPtr = &qualified
			}
			return core.FormatGithubItemTitle(repoPtr, n, title, 80)
		}
	}
	return ""
}

// WithMessageNames refreshes recipient names for display without changing the recorded call.
func WithMessageNames(item *core.TranscriptItem, resolve func(string) string) *core.TranscriptItem {
	const verb = "mj_send_message"
	if item == nil || resolve == nil {
		return item
	}
	body, ok := item.Body.(core.TranscriptBodyTool)
	if !ok {
		return item
	}
	if p := body.Presentation; p == nil || (p.Summary != verb && !strings.HasPrefix(p.Summary, verb+" ")) {
		if (p != nil && p.SummaryVersion >= ToolSummaryVersion) || !bytes.Contains(body.Call.Value(), []byte("send_message")) {
			return item
		}
	}
	call, err := body.Call.Decode()
	if err != nil || toolCallStatus(&call) == acp.ToolCallStatusFailed {
		return item
	}
	tool, protected := ResolveMjolnirMCPCall(&call)
	if !protected || tool.CanonicalTitle() != "mj-agents.send_message" {
		return item
	}

	var recipients core.MessageRecipients
	if p := body.Presentation; p != nil && p.MessageRecipients != nil {
		recipients = *p.MessageRecipients
	} else {
		recipients = callMessageRecipients(&call)
	}
	target, live := formatMessageRecipients(recipients, resolve)
	if !live || target == "" {
		return item
	}
	p := core.ToolCallPresentation{ToolKind: toolCallKind(&call)}
	if body.Presentation != nil {
		p = *body.Presentation
	}
	p.Summary = verb
	p.SummaryVersion = ToolSummaryVersion
	p = finishMjSummary(p, verb, target, "", recipients.FromOutput)
	if p.Summary == verb {
		return item
	}
	if old := body.Presentation; old != nil && old.SummaryVersion == p.SummaryVersion &&
		old.Summary == p.Summary && old.SourceKind == p.SourceKind && old.Source.Equal(p.Source) {
		return item
	}
	body.Presentation = &p
	updated := *item
	updated.Body = body
	return &updated
}

func messageRecipientID(entry map[string]any) string {
	for _, key := range []string{"session_id", "child_session_id", "recipient"} {
		if id, _ := entry[key].(string); id != "" {
			return id
		}
	}
	return ""
}

func callMessageRecipients(call *acp.ToolCall) core.MessageRecipients {
	objects := core.UnwrapMCPResultObjects(call.RawOutput, callContentTexts(call.Content))
	return messageRecipients(objects, mjolnirRawArgs(call.RawInput), true)
}

// Recorded summaries prefer titled output and otherwise use the input.
// For live names an output ID alone is authoritative, even without a title.
func messageRecipients(objects []map[string]any, args map[string]any, live bool) core.MessageRecipients {
	for _, object := range objects {
		results, _ := object["results"].([]any)
		title, _ := object["session_title"].(string)
		if len(results) == 0 && title == "" && (!live || messageRecipientID(object) == "") {
			continue
		}
		r, titled := collectRecipients(object, results, args)
		if titled || (live && r.FromOutput) {
			return r
		}
	}
	r, _ := collectRecipients(nil, nil, args)
	return r
}

func recipientLabelLimit(batch bool) int {
	if batch {
		return 48
	}
	return 64
}

func collectRecipients(object map[string]any, results []any, args map[string]any) (r core.MessageRecipients, titled bool) {
	ids, _ := args["session_ids"].([]any)
	r.Batch = len(ids) != 0 || len(results) != 0
	if !r.Batch {
		results = []any{object}
		ids = []any{args["session_id"]}
	}
	r.Count = max(len(results), len(ids))
	for i := range r.Count {
		var entry map[string]any
		if i < len(results) {
			entry, _ = results[i].(map[string]any)
		}
		id := messageRecipientID(entry)
		r.FromOutput = r.FromOutput || id != ""
		if id == "" && i < len(ids) {
			id, _ = ids[i].(string)
		}
		fallback, _ := shortSessionID(id)
		if accepted, ok := entry["accepted"].(bool); ok && !accepted {
			r.FromOutput = true
			id = ""
		} else {
			id = safeShortToken(id, 128)
			title, _ := entry["session_title"].(string)
			if name := safeLabel(title, recipientLabelLimit(r.Batch)); name != "" {
				titled, r.FromOutput = true, true
				fallback = name
			}
		}
		if i < len(r.First) {
			r.First[i] = core.MessageRecipient{ID: id, Fallback: fallback}
		}
	}
	return r, titled
}

func formatMessageRecipients(r core.MessageRecipients, resolve func(string) string) (target string, live bool) {
	var names []string
	for _, recipient := range r.First {
		name := recipient.Fallback
		if recipient.ID != "" && resolve != nil {
			if current := safeLabel(resolve(recipient.ID), recipientLabelLimit(r.Batch)); current != "" {
				name, live = current, true
			}
		}
		if name != "" {
			names = append(names, name)
		}
	}
	target = strings.Join(names, ", ")
	if r.Count > len(r.First) && target != "" {
		target += fmt.Sprintf(" +%d", r.Count-len(r.First))
	}
	return target, live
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
