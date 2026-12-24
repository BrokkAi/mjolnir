// Port of mj-worker-mcp/src/util_mcp.rs.
//
// Stdio bridge for the worker's selective utility tools.

package workermcp

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// UtilMCPServeStdio is util_mcp::serve_stdio.
func UtilMCPServeStdio(socket string, harness core.HarnessKind, githubSubscribe bool) error {
	return utilMCPServe(socket, harness, githubSubscribe, os.Stdin, os.Stdout)
}

func utilMCPServe(socket string, harness core.HarnessKind, githubSubscribe bool, reader io.Reader, writer io.Writer) error {
	capabilities := core.UtilMcpCapabilitiesForLaunch(harness, githubSubscribe)
	names := capabilities.ToolNames()
	instructions := fmt.Sprintf("Worker utility tools: %s. Background notifications are delivered to this session.",
		strings.Join(names, ", "))
	tools := make([]any, 0, len(names))
	for _, name := range names {
		tools = append(tools, utilMCPDefinition(name))
	}
	return Serve(reader, writer, MCPServer{
		Name:             core.UtilMCPServer,
		Instructions:     &instructions,
		Tools:            tools,
		ProgressInterval: ProgressInterval,
		Call: func(params any, present bool, _ *Progress) (any, bool, error) {
			response, err := func() (*core.UtilMcpRpcResponse, error) {
				if !present {
					return nil, errors.New("tools/call is missing params")
				}
				object, _ := params.(jsonvalue.Object)
				nameValue, _ := object.Get("name")
				name, ok := nameValue.(string)
				if !ok {
					return nil, errors.New("tool name is missing")
				}
				if !capabilities.SupportsTool(name) {
					return nil, fmt.Errorf("tool %s is not enabled for %s", name, harness.ID())
				}
				arguments, ok := object.Get("arguments")
				if !ok {
					arguments = jsonvalue.Object{}
				}
				return utilMCPRequest(socket, name, arguments)
			}()
			switch {
			case err != nil:
				return jsonvalue.Object{{Key: "error", Value: err.Error()}}, true, nil
			case response.Ok:
				if len(response.Result) == 0 {
					return nil, false, nil
				}
				result, err := jsonvalue.Parse(response.Result)
				if err != nil {
					return nil, false, err
				}
				return result, false, nil
			default:
				message := "worker tool failed"
				if response.Error != nil {
					message = *response.Error
				}
				return jsonvalue.Object{{Key: "error", Value: message}}, true, nil
			}
		},
	})
}

func utilMCPRequest(socket, tool string, arguments any) (*core.UtilMcpRpcResponse, error) {
	// Web fetch has a 30s HTTP deadline; the GitHub subscription tools share
	// the sub-agent worker/daemon reply budget (120s) so the worker's own
	// deadline fires first. Local control calls answer immediately.
	var timeout time.Duration
	switch tool {
	case "gh_subscribe", "gh_unsubscribe", "gh_subscriptions":
		timeout = ReplyTimeout
	case "web_fetch":
		timeout = 60 * time.Second
	default:
		timeout = 15 * time.Second
	}
	request := jsonvalue.Object{{Key: "tool", Value: tool}, {Key: "arguments", Value: arguments}}
	reply, err := SocketRequest[core.UtilMcpRpcResponse](socket, request, "mj-util", timeout)
	if err != nil {
		return nil, err
	}
	if reply == nil {
		return nil, errors.New("mj-util worker reply timed out")
	}
	return reply, nil
}

func utilMCPProperty(fields ...jsonvalue.Member) jsonvalue.Object { return jsonvalue.Object(fields) }

func utilMCPDefinition(name string) any {
	type member = jsonvalue.Member
	var (
		description string
		properties  jsonvalue.Object
		required    []any
	)
	switch name {
	case "gh_subscribe":
		description = "Subscribe this session to GitHub activity. Give exactly one of `target` or `query`. With `target`, you are notified of future comments, reviews, and pull request state changes (merged, closed, reopened) on that issue or pull request — the same notifications delivered for items this session creates. With `query`, you are notified once for each issue or pull request created after you subscribe, the first time it matches a GitHub search of one of this session's GitHub repositories (a new issue that gains a matching label later is reported then); items that existed when you subscribed are never reported, and other repositories are refused. A query supports repo:owner/name, is:issue, is:pr, is:open, is:closed, author:, -author:, assignee:, -assignee:, no:assignee, label: (repeat for all, or comma-separate for any), -label:, no:label, in:title, in:body, plain words and \"quoted phrases\" matched as whole words in the title and body; anything else, including org:, milestone:, created:, OR and comment text, is refused. With `follow`, each reported item is also followed for comments as `target` would. A query subscription lasts until you cancel it with gh_unsubscribe; gh_subscriptions lists them."
		properties = jsonvalue.Object{
			{Key: "target", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "GitHub issue or pull request URL (e.g. https://github.com/owner/repo/pull/123), owner/repo#123, or #123 when this session has a single GitHub repository."})},
			{Key: "query", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "GitHub issue search text such as `is:issue label:bug crash`, or a github.com issues or pulls search URL copied from the browser. Uses repo:owner/name naming one of this session's GitHub repositories, or the session's single GitHub repository when omitted."})},
			{Key: "follow", Value: utilMCPProperty(member{Key: "type", Value: "boolean"}, member{Key: "default", Value: false}, member{Key: "description", Value: "With `query`: also follow each reported item for comments and state changes."})},
		}
		required = []any{}
	case "gh_unsubscribe":
		description = "Cancel a GitHub query subscription made with gh_subscribe(query)."
		properties = jsonvalue.Object{
			{Key: "subscription_id", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "The subscription id, such as ghq-1, returned by gh_subscribe or listed by gh_subscriptions."})},
		}
		required = []any{"subscription_id"}
	case "gh_subscriptions":
		description = "List this session's GitHub query subscriptions."
		properties = jsonvalue.Object{}
		required = []any{}
	case core.ParkToolName:
		description = "Tell Mjolnir whether it may stop this session's processes while the session is idle. The conversation is kept and continues when someone sends a message, but anything that only a running session can finish is lost: your own timers and cron jobs, background jobs, sub-agents. When Mjolnir announces that it is about to stop the idle session, call this with `waiting_for` if you wait for such a thing; the session then keeps running, and you are told again after it has been idle for as long once more. Otherwise you need not call it. Without `waiting_for`, the session is stopped as soon as it is idle; do that only when the user tells you to."
		properties = jsonvalue.Object{
			{Key: "waiting_for", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "What you wait for that stopping the session would lose, such as a timer, a cron job, a background job or a sub-agent. A reply that only the user can give is not such a thing."})},
		}
		required = []any{}
	case "web_fetch":
		description = "Fetch an HTTP(S) URL as Markdown, text, or raw content with character paging."
		properties = jsonvalue.Object{
			{Key: "url", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "HTTP or HTTPS URL to read."})},
			{Key: "format", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "enum", Value: []any{"markdown", "text", "raw"}}, member{Key: "default", Value: "markdown"}, member{Key: "description", Value: "Output representation."})},
			{Key: "offset", Value: utilMCPProperty(member{Key: "type", Value: "integer"}, member{Key: "minimum", Value: 0}, member{Key: "default", Value: 0}, member{Key: "description", Value: "Starting character offset."})},
			{Key: "max_chars", Value: utilMCPProperty(member{Key: "type", Value: "integer"}, member{Key: "minimum", Value: 1}, member{Key: "default", Value: 32768}, member{Key: "description", Value: "Maximum characters returned."})},
		}
		required = []any{"url"}
	case "monitor":
		description = "Run a background shell command and deliver stdout as session wake notifications."
		properties = jsonvalue.Object{
			{Key: "description", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Short purpose of this watch."})},
			{Key: "command", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Shell command to run in the session directory."})},
			{Key: "timeout_ms", Value: utilMCPProperty(member{Key: "type", Value: "integer"}, member{Key: "minimum", Value: 0}, member{Key: "default", Value: 300000}, member{Key: "description", Value: "Lifetime in milliseconds; zero runs until stopped."})},
			{Key: "persistent", Value: utilMCPProperty(member{Key: "type", Value: "boolean"}, member{Key: "default", Value: false}, member{Key: "description", Value: "Run until stopped or session end, ignoring timeout_ms."})},
		}
		required = []any{"description", "command"}
	case "monitor_stop":
		description = "Stop a monitor and its process group."
		properties = jsonvalue.Object{
			{Key: "task_id", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Monitor task identifier."})},
		}
		required = []any{"task_id"}
	case "monitor_list":
		description = "List active monitors."
		properties = jsonvalue.Object{}
		required = []any{}
	case "cron_create":
		description = "Schedule a local-time prompt; recurring jobs expire after seven days."
		properties = jsonvalue.Object{
			{Key: "cron", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Five local-time fields: minute hour day-of-month month day-of-week."})},
			{Key: "prompt", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Prompt to deliver when the job fires."})},
			{Key: "recurring", Value: utilMCPProperty(member{Key: "type", Value: "boolean"}, member{Key: "default", Value: true}, member{Key: "description", Value: "Repeat after firing; false creates a one-shot job."})},
		}
		required = []any{"cron", "prompt"}
	case "cron_list":
		description = "List cron jobs and their next local fire times."
		properties = jsonvalue.Object{}
		required = []any{}
	case "cron_delete":
		description = "Delete a cron job."
		properties = jsonvalue.Object{
			{Key: "id", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Cron job identifier."})},
		}
		required = []any{"id"}
	case "schedule_wakeup":
		description = "Replace the pending dynamic wakeup, or cancel it with stop; leaves cron jobs intact."
		properties = jsonvalue.Object{
			{Key: "delay_seconds", Value: utilMCPProperty(member{Key: "type", Value: "integer"}, member{Key: "description", Value: "Delay clamped to 60..=3600 seconds; required unless stop is true."})},
			{Key: "prompt", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Wake prompt; required unless stop is true."})},
			{Key: "reason", Value: utilMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Reason for waking; required unless stop is true."})},
			{Key: "stop", Value: utilMCPProperty(member{Key: "type", Value: "boolean"}, member{Key: "default", Value: false}, member{Key: "description", Value: "Cancel the pending dynamic wakeup."})},
			{Key: "noop", Value: utilMCPProperty(member{Key: "type", Value: "boolean"}, member{Key: "default", Value: false}, member{Key: "description", Value: "Record whether the current loop check found no change to report (metadata only; the wakeup still fires)."})},
		}
		required = []any{}
	default:
		panic("capability registry returned unknown tool")
	}
	schema := jsonvalue.Object{
		{Key: "type", Value: "object"},
		{Key: "properties", Value: properties},
		{Key: "required", Value: required},
	}
	definition := jsonvalue.Object{
		{Key: "name", Value: name},
		{Key: "description", Value: description},
		{Key: "inputSchema", Value: schema},
	}
	switch name {
	case "gh_subscribe", "gh_unsubscribe", core.ParkToolName:
		definition.Set("annotations", jsonvalue.Object{
			{Key: "readOnlyHint", Value: false},
			{Key: "destructiveHint", Value: false},
			{Key: "idempotentHint", Value: true},
		})
	case "gh_subscriptions":
		definition.Set("annotations", jsonvalue.Object{{Key: "readOnlyHint", Value: true}})
	}
	return definition
}
