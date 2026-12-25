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
	if call.RawInput == nil && previous != nil && previous.SourceKind == core.ToolSummarySourceKindRawInput && strings.HasPrefix(previous.Summary, verb+" ") {
		kept := *previous
		kept.ToolKind = kind
		return kept
	}
	p := core.ToolCallPresentation{Summary: verb, Source: core.NewPackedText(verb), SourceKind: core.ToolSummarySourceKindTitle, ToolKind: kind, SummaryVersion: ToolSummaryVersion}
	target, source := mjolnirToolTarget(tool, mjolnirRawArgs(call.RawInput))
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
	}
	return p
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

var githubTargetPattern = regexp.MustCompile(`^([a-zA-Z0-9-]{1,39}/[a-zA-Z0-9_.-]{1,100})?#[0-9]{1,20}$`)
var githubIssue = regexp.MustCompile(`^/([^/]+/[^/]+)/(issues|pull)/([0-9]+)$`)

func safeGitHubTarget(s string) string {
	s = strings.TrimSpace(s)
	if u, err := url.Parse(s); err == nil && u.Scheme == "https" && u.Host == "github.com" && u.User == nil {
		if m := githubIssue.FindStringSubmatch(strings.TrimSuffix(u.Path, "/")); m != nil {
			s = m[1] + "#" + m[3]
		}
	}
	if !githubTargetPattern.MatchString(s) {
		return ""
	}
	return safeShortToken(s, 160)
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
