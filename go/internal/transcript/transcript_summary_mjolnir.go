package transcript

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	acp "github.com/BrokkAi/acp-go/schema/unstable"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ResolveMjolnirMCPCall prefers a complete envelope, then a structured name or title.
// A server alone establishes privacy but cannot override a known tool.
func ResolveMjolnirMCPCall(call *acp.ToolCall) (core.MjolnirMCPTool, string, bool) {
	var envelope struct{ Server, Tool string }
	if len(call.RawInput) > 0 && json.Unmarshal(call.RawInput, &envelope) == nil && envelope.Server != "" {
		if t, ok := core.ProtectedMjolnirMCPInput(map[string]any{"server": envelope.Server, "tool": envelope.Tool}); ok {
			t2, s, p2 := resolveProtectedTitle(stringValue(call.Name), call.Title)
			if t.Tool != "unknown" {
				if p2 && t2 == t {
					return t, s, true
				}
				return t, "", true
			}
			if p2 && t2.Tool != "unknown" {
				return t2, s, true
			}
			return t, "", true
		}
		if core.IsToolNameToken(envelope.Tool) {
			return core.MjolnirMCPTool{Server: envelope.Server, Tool: envelope.Tool}, "", false
		}
	}
	return resolveProtectedTitle(stringValue(call.Name), call.Title)
}

func resolveProtectedTitle(name, title string) (core.MjolnirMCPTool, string, bool) {
	var unprotected core.MjolnirMCPTool
	for _, s := range []string{name, title} {
		if t, suffix, ok := core.ParseMjolnirMCPToolTitle(s); ok {
			if core.IsProtectedMjolnirMCPServer(t.Server) {
				if s != title || !strings.HasPrefix(strings.TrimSpace(title), "mcp  ") {
					suffix = ""
				}
				return t, suffix, true
			}
			if unprotected.Tool == "" {
				unprotected = t
			}
			continue
		}
		if core.IsProtectedMjolnirMCPToolName(s) {
			return core.MjolnirMCPTool{Server: core.SubagentMCPServer, Tool: "unknown"}, "", true
		}
	}
	return unprotected, "", false
}

func mjolnirRawArgs(raw json.RawMessage) map[string]any {
	var input map[string]any
	if json.Unmarshal(raw, &input) != nil {
		return nil
	}
	args, _ := core.UnwrapMjolnirMCPArguments(input).(map[string]any)
	return args
}

func mjToolPresentation(call *acp.ToolCall, tool core.MjolnirMCPTool, suffix string, previous *core.ToolCallPresentation) core.ToolCallPresentation {
	kind := toolCallKind(call)
	verb := tool.DisplayName()
	if call.RawInput == nil && suffix == "" && previous != nil && previous.SourceKind == core.ToolSummarySourceKindRawInput && strings.HasPrefix(previous.Summary, verb+" ") {
		kept := *previous
		kept.ToolKind = kind
		return kept
	}
	p := core.ToolCallPresentation{Summary: verb, Source: core.NewPackedText(verb), SourceKind: core.ToolSummarySourceKindTitle, ToolKind: kind, SummaryVersion: ToolSummaryVersion}
	target, source, raw := mjolnirToolTarget(tool, mjolnirRawArgs(call.RawInput), suffix)
	if target != "" {
		p.Summary += " " + target
		if source == "" {
			source = target
		}
		p.Source = core.NewPackedText(boundSummarySource(verb + " " + OneLine(core.SanitizeTerminalText(source), commandPreviewLimit)))
		if raw {
			p.SourceKind = core.ToolSummarySourceKindRawInput
		}
	}
	return p
}

// TrimProtectedPresentation prepares a protected Mjolnir presentation for
// retention once call.Title is scrubbed to the canonical tool name. A target
// extracted from a DSH title suffix cannot be rebuilt from the scrubbed title
// on a later summary-version bump, so mark its source trimmed.
func TrimProtectedPresentation(p *core.ToolCallPresentation, tool core.MjolnirMCPTool) {
	p.Source = core.PackedText{}
	p.DetailTrimmed = true
	if p.SourceKind == core.ToolSummarySourceKindTitle && p.Summary != tool.DisplayName() {
		p.SourceKind = core.ToolSummarySourceKindRawInput
	}
}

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

var githubTargetPattern = regexp.MustCompile(`^([a-zA-Z0-9-]+/[a-zA-Z0-9_.-]+)?#[0-9]+$`)
var githubIssue = regexp.MustCompile(`^/([^/]+/[^/]+)/(issues|pull)/([0-9]+)$`)

func safeGitHubTarget(s string) string {
	s = strings.TrimSpace(s)
	if u, err := url.Parse(s); err == nil && u.Scheme == "https" && u.Host == "github.com" && u.User == nil {
		if m := githubIssue.FindStringSubmatch(strings.TrimSuffix(u.Path, "/")); m != nil {
			s = m[1] + "#" + m[3]
		}
	}
	if githubTargetPattern.MatchString(s) {
		return s
	}
	return ""
}

func mjolnirToolTarget(tool core.MjolnirMCPTool, args map[string]any, dshSuffix string) (target, source string, fromRaw bool) {
	get := func(key string) string { s, _ := args[key].(string); return s }
	path := func(key string) (string, string, bool) {
		s := get(key)
		b, _ := summaryFileName(s)
		return b, s, true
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
		if get("path") != "" {
			return path("path")
		}
		target, _ = summaryFileName(dshSuffix)
		return target, dshSuffix, false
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
		if cmd := get("command"); cmd != "" {
			if summary, ok := summarizeShell(cmd, 0); ok {
				if _, secret := redactCommand(summary); !secret {
					target = summary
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
		if base, s, _ := path("project"); base != "" {
			return base, s, true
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
			if base, s, _ := path("project"); base != "" {
				return base, s, true
			}
			if tool.Tool != "summarize_actions" {
				target = ids()
			}
		}
	}
	return target, source, true
}
