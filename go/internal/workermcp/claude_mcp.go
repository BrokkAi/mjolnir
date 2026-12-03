// Port of mj-worker-mcp/src/claude_mcp.rs.
//
// Stdio bridge for the worker's selective utility tools.

package workermcp

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ClaudeMCPServeStdio is claude_mcp::serve_stdio.
func ClaudeMCPServeStdio(socket string, harness core.HarnessKind) error {
	return claudeMCPServe(socket, harness, os.Stdin, os.Stdout)
}

func claudeMCPServe(socket string, harness core.HarnessKind, reader io.Reader, writer io.Writer) error {
	capabilities := core.ClaudeMcpCapabilitiesForHarness(harness)
	names := capabilities.ToolNames()
	instructions := fmt.Sprintf("Worker utility tools: %s. Background notifications are delivered to this session.",
		strings.Join(names, ", "))
	tools := make([]any, 0, len(names))
	for _, name := range names {
		tools = append(tools, claudeMCPDefinition(name))
	}
	return Serve(reader, writer, MCPServer{
		Name:             core.ClaudeMCPServer,
		Instructions:     &instructions,
		Tools:            tools,
		ProgressInterval: ProgressInterval,
		Call: func(params any, present bool, _ *Progress) (any, bool, error) {
			response, err := func() (*core.ClaudeMcpRpcResponse, error) {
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
				return claudeMCPRequest(socket, name, arguments)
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

func claudeMCPRequest(socket, tool string, arguments any) (*core.ClaudeMcpRpcResponse, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("mj-claude worker sockets require Unix")
	}
	// Web fetch has a 30s HTTP deadline; allow its response to arrive.
	// Control calls should answer immediately and get a shorter
	// stalled-peer deadline.
	seconds := 15
	if tool == "web_fetch" {
		seconds = 60
	}
	request := jsonvalue.Object{{Key: "tool", Value: tool}, {Key: "arguments", Value: arguments}}
	reply, err := SocketRequest[core.ClaudeMcpRpcResponse](socket, request, "mj-claude", time.Duration(seconds)*time.Second)
	if err != nil {
		return nil, err
	}
	if reply == nil {
		return nil, errors.New("mj-claude worker reply timed out")
	}
	return reply, nil
}

func claudeMCPProperty(fields ...jsonvalue.Member) jsonvalue.Object { return jsonvalue.Object(fields) }

func claudeMCPDefinition(name string) any {
	type member = jsonvalue.Member
	var (
		description string
		properties  jsonvalue.Object
		required    []any
	)
	switch name {
	case "web_fetch":
		description = "Fetch an HTTP(S) URL as Markdown, text, or raw content with character paging."
		properties = jsonvalue.Object{
			{Key: "url", Value: claudeMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "HTTP or HTTPS URL to read."})},
			{Key: "format", Value: claudeMCPProperty(member{Key: "type", Value: "string"}, member{Key: "enum", Value: []any{"markdown", "text", "raw"}}, member{Key: "default", Value: "markdown"}, member{Key: "description", Value: "Output representation."})},
			{Key: "offset", Value: claudeMCPProperty(member{Key: "type", Value: "integer"}, member{Key: "minimum", Value: 0}, member{Key: "default", Value: 0}, member{Key: "description", Value: "Starting character offset."})},
			{Key: "max_chars", Value: claudeMCPProperty(member{Key: "type", Value: "integer"}, member{Key: "minimum", Value: 1}, member{Key: "default", Value: 32768}, member{Key: "description", Value: "Maximum characters returned."})},
		}
		required = []any{"url"}
	case "monitor":
		description = "Run a background shell command and deliver stdout as session wake notifications."
		properties = jsonvalue.Object{
			{Key: "description", Value: claudeMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Short purpose of this watch."})},
			{Key: "command", Value: claudeMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Shell command to run in the session directory."})},
			{Key: "timeout_ms", Value: claudeMCPProperty(member{Key: "type", Value: "integer"}, member{Key: "minimum", Value: 0}, member{Key: "default", Value: 300000}, member{Key: "description", Value: "Lifetime in milliseconds; zero runs until stopped."})},
			{Key: "persistent", Value: claudeMCPProperty(member{Key: "type", Value: "boolean"}, member{Key: "default", Value: false}, member{Key: "description", Value: "Run until stopped or session end, ignoring timeout_ms."})},
		}
		required = []any{"description", "command"}
	case "monitor_stop":
		description = "Stop a monitor and its process group."
		properties = jsonvalue.Object{
			{Key: "task_id", Value: claudeMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Monitor task identifier."})},
		}
		required = []any{"task_id"}
	case "monitor_list":
		description = "List active monitors."
		properties = jsonvalue.Object{}
		required = []any{}
	case "cron_create":
		description = "Schedule a local-time prompt; recurring non-durable jobs expire after seven days."
		properties = jsonvalue.Object{
			{Key: "cron", Value: claudeMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Five local-time fields: minute hour day-of-month month day-of-week."})},
			{Key: "prompt", Value: claudeMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Prompt to deliver when the job fires."})},
			{Key: "recurring", Value: claudeMCPProperty(member{Key: "type", Value: "boolean"}, member{Key: "default", Value: true}, member{Key: "description", Value: "Repeat after firing; false creates a one-shot job."})},
			{Key: "durable", Value: claudeMCPProperty(member{Key: "type", Value: "boolean"}, member{Key: "default", Value: false}, member{Key: "description", Value: "Persist this job across worker restarts."})},
		}
		required = []any{"cron", "prompt"}
	case "cron_list":
		description = "List cron jobs and their next local fire times."
		properties = jsonvalue.Object{}
		required = []any{}
	case "cron_delete":
		description = "Delete a cron job."
		properties = jsonvalue.Object{
			{Key: "id", Value: claudeMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Cron job identifier."})},
		}
		required = []any{"id"}
	case "schedule_wakeup":
		description = "Replace the pending dynamic wakeup, or cancel it with stop; leaves cron jobs intact."
		properties = jsonvalue.Object{
			{Key: "delay_seconds", Value: claudeMCPProperty(member{Key: "type", Value: "integer"}, member{Key: "description", Value: "Delay clamped to 60..=3600 seconds; required unless stop is true."})},
			{Key: "prompt", Value: claudeMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Wake prompt; required unless stop is true."})},
			{Key: "reason", Value: claudeMCPProperty(member{Key: "type", Value: "string"}, member{Key: "description", Value: "Reason for waking; required unless stop is true."})},
			{Key: "stop", Value: claudeMCPProperty(member{Key: "type", Value: "boolean"}, member{Key: "default", Value: false}, member{Key: "description", Value: "Cancel the pending dynamic wakeup."})},
			{Key: "noop", Value: claudeMCPProperty(member{Key: "type", Value: "boolean"}, member{Key: "default", Value: false}, member{Key: "description", Value: "Record whether the current loop check found no change to report (metadata only; the wakeup still fires)."})},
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
	return jsonvalue.Object{
		{Key: "name", Value: name},
		{Key: "description", Value: description},
		{Key: "inputSchema", Value: schema},
	}
}
