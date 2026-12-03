// Port of mj-core/src/claude_mcp.rs.
//
// Selective utility capabilities and the worker-local JSON-line protocol.

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
)

// ClaudeMCPServer is the name of the worker's selective utility MCP server.
const ClaudeMCPServer = "mj-claude"

// ClaudeMcpCapability is one group of utility tools.
type ClaudeMcpCapability int

const (
	ClaudeMcpCapabilityWebFetch ClaudeMcpCapability = iota
	ClaudeMcpCapabilityMonitor
	ClaudeMcpCapabilityCron
	ClaudeMcpCapabilityScheduleWakeup
)

// ClaudeMcpCapabilities is the utility tools a harness lacks a native
// equivalent for.
type ClaudeMcpCapabilities struct {
	capabilities []ClaudeMcpCapability
}

// ClaudeMcpCapabilitiesForHarness is Rust's `ClaudeMcpCapabilities::for_harness`.
func ClaudeMcpCapabilitiesForHarness(harness HarnessKind) ClaudeMcpCapabilities {
	var capabilities []ClaudeMcpCapability
	switch harness {
	case HarnessKindClaude:
	case HarnessKindCodex:
		capabilities = []ClaudeMcpCapability{ClaudeMcpCapabilityWebFetch, ClaudeMcpCapabilityMonitor, ClaudeMcpCapabilityCron, ClaudeMcpCapabilityScheduleWakeup}
	case HarnessKindAntigravity:
		capabilities = []ClaudeMcpCapability{ClaudeMcpCapabilityWebFetch, ClaudeMcpCapabilityMonitor}
	case HarnessKindOpenCode, HarnessKindDsh, HarnessKindGrok:
		capabilities = []ClaudeMcpCapability{ClaudeMcpCapabilityMonitor, ClaudeMcpCapabilityCron, ClaudeMcpCapabilityScheduleWakeup}
	case HarnessKindKimi:
		capabilities = []ClaudeMcpCapability{ClaudeMcpCapabilityMonitor, ClaudeMcpCapabilityScheduleWakeup}
	case HarnessKindMuse:
		capabilities = []ClaudeMcpCapability{ClaudeMcpCapabilityScheduleWakeup}
	}
	return ClaudeMcpCapabilities{capabilities: capabilities}
}

func (c ClaudeMcpCapabilities) IsEmpty() bool { return len(c.capabilities) == 0 }

func (c ClaudeMcpCapabilities) Contains(capability ClaudeMcpCapability) bool {
	return slices.Contains(c.capabilities, capability)
}

func (c ClaudeMcpCapabilities) Capabilities() []ClaudeMcpCapability {
	return slices.Clone(c.capabilities)
}

// ToolNames is the tools these capabilities list, in capability order.
func (c ClaudeMcpCapabilities) ToolNames() []string {
	names := []string{}
	for _, capability := range c.capabilities {
		switch capability {
		case ClaudeMcpCapabilityWebFetch:
			names = append(names, "web_fetch")
		case ClaudeMcpCapabilityMonitor:
			names = append(names, "monitor", "monitor_stop", "monitor_list")
		case ClaudeMcpCapabilityCron:
			names = append(names, "cron_create", "cron_list", "cron_delete")
		case ClaudeMcpCapabilityScheduleWakeup:
			names = append(names, "schedule_wakeup")
		}
	}
	return names
}

func (c ClaudeMcpCapabilities) SupportsTool(name string) bool {
	return slices.Contains(c.ToolNames(), name)
}

// ClaudeMcpServerArgs is the worker arguments that start the stdio bridge.
func ClaudeMcpServerArgs(socket string, harness HarnessKind) []string {
	return []string{"worker", "claude-mcp", "--socket", socket, "--harness", harness.ID()}
}

// ClaudeMcpRpcRequest is one tool call the bridge forwards to the worker.
type ClaudeMcpRpcRequest struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
}

// UnmarshalJSON decodes as serde does: both members are required, names
// match exactly, and `tool` must be a string. Other members are ignored.
func (r *ClaudeMcpRpcRequest) UnmarshalJSON(data []byte) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}
	if members == nil {
		return errors.New("invalid type: null, expected struct ClaudeMcpRpcRequest")
	}
	tool, ok := members["tool"]
	if !ok {
		return errors.New("missing field `tool`")
	}
	arguments, ok := members["arguments"]
	if !ok {
		return errors.New("missing field `arguments`")
	}
	if bytes.Equal(bytes.TrimSpace(tool), []byte("null")) {
		return errors.New("invalid type: null, expected a string")
	}
	var name string
	if err := json.Unmarshal(tool, &name); err != nil {
		return err
	}
	*r = ClaudeMcpRpcRequest{Tool: name, Arguments: arguments}
	return nil
}

// ClaudeMcpRpcResponse is the worker's answer to one tool call.
type ClaudeMcpRpcResponse struct {
	Ok     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *string         `json:"error,omitempty"`
}
