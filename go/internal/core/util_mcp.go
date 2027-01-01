// Port of mj-core/src/util_mcp.rs.
//
// Selective utility capabilities and the worker-local JSON-line protocol.

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
)

// UtilMCPServer is the name of the worker's selective utility MCP server.
const UtilMCPServer = "mj-util"

// LegacyClaudeMCPServer is the name the server had before it was renamed.
// Profiles and grants written under it are removed, never reused.
const LegacyClaudeMCPServer = "mj-claude"

// GithubSubscribeTools are the tools the GitHub subscription capability
// offers.
var GithubSubscribeTools = [3]string{"gh_subscribe", "gh_unsubscribe", "gh_subscriptions"}

// UtilMcpCapability is one group of utility tools.
type UtilMcpCapability int

const (
	UtilMcpCapabilityWebFetch UtilMcpCapability = iota
	UtilMcpCapabilityMonitor
	UtilMcpCapabilityCron
	UtilMcpCapabilityScheduleWakeup
	UtilMcpCapabilityGithubSubscribe
	UtilMcpCapabilityPark
)

// UtilMcpCapabilities is the utility tools a harness lacks a native
// equivalent for, and park, which every harness gets.
type UtilMcpCapabilities struct {
	capabilities []UtilMcpCapability
}

// UtilMcpCapabilitiesForHarness is Rust's `UtilMcpCapabilities::for_harness`.
func UtilMcpCapabilitiesForHarness(harness HarnessKind) UtilMcpCapabilities {
	return UtilMcpCapabilitiesForLaunch(harness, false)
}

// UtilMcpCapabilitiesForLaunch is Rust's `UtilMcpCapabilities::for_launch`:
// the harness's capabilities, plus GitHub subscription when the launch
// offers it.
func UtilMcpCapabilitiesForLaunch(harness HarnessKind, githubSubscribe bool) UtilMcpCapabilities {
	var capabilities []UtilMcpCapability
	switch harness {
	case HarnessKindRiver:
		return UtilMcpCapabilities{}
	case HarnessKindClaude, HarnessKindMcode:
	case HarnessKindCodex:
		capabilities = []UtilMcpCapability{UtilMcpCapabilityWebFetch, UtilMcpCapabilityMonitor, UtilMcpCapabilityCron, UtilMcpCapabilityScheduleWakeup}
	case HarnessKindAntigravity:
		capabilities = []UtilMcpCapability{UtilMcpCapabilityWebFetch, UtilMcpCapabilityMonitor}
	case HarnessKindOpenCode, HarnessKindDsh, HarnessKindGrok, HarnessKindCopilot, HarnessKindVibe:
		capabilities = []UtilMcpCapability{UtilMcpCapabilityMonitor, UtilMcpCapabilityCron, UtilMcpCapabilityScheduleWakeup}
	case HarnessKindKimi:
		capabilities = []UtilMcpCapability{UtilMcpCapabilityMonitor, UtilMcpCapabilityScheduleWakeup}
	case HarnessKindMuse, HarnessKindMuseNative:
		capabilities = []UtilMcpCapability{UtilMcpCapabilityScheduleWakeup}
	}
	if githubSubscribe {
		capabilities = append(capabilities, UtilMcpCapabilityGithubSubscribe)
	}
	return UtilMcpCapabilities{capabilities: append(capabilities, UtilMcpCapabilityPark)}
}

func (c UtilMcpCapabilities) Contains(capability UtilMcpCapability) bool {
	return slices.Contains(c.capabilities, capability)
}

func (c UtilMcpCapabilities) Capabilities() []UtilMcpCapability {
	return slices.Clone(c.capabilities)
}

// ToolNames is the tools these capabilities list, in capability order.
func (c UtilMcpCapabilities) ToolNames() []string {
	names := []string{}
	for _, capability := range c.capabilities {
		switch capability {
		case UtilMcpCapabilityWebFetch:
			names = append(names, "web_fetch")
		case UtilMcpCapabilityMonitor:
			names = append(names, "monitor", "monitor_stop", "monitor_list")
		case UtilMcpCapabilityCron:
			names = append(names, "cron_create", "cron_list", "cron_delete")
		case UtilMcpCapabilityScheduleWakeup:
			names = append(names, "schedule_wakeup")
		case UtilMcpCapabilityGithubSubscribe:
			names = append(names, GithubSubscribeTools[:]...)
		case UtilMcpCapabilityPark:
			names = append(names, ParkToolName)
		}
	}
	return names
}

func (c UtilMcpCapabilities) SupportsTool(name string) bool {
	return slices.Contains(c.ToolNames(), name)
}

// UtilMcpServerArgs is the worker arguments that start the stdio bridge.
func UtilMcpServerArgs(socket string, harness HarnessKind, githubSubscribe bool) []string {
	args := []string{"worker", "util-mcp", "--socket", socket, "--harness", harness.ID()}
	if githubSubscribe {
		args = append(args, "--github-subscribe")
	}
	return args
}

// UtilMcpRpcRequest is one tool call the bridge forwards to the worker.
type UtilMcpRpcRequest struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
}

// UnmarshalJSON decodes as serde does: both members are required, names
// match exactly, and `tool` must be a string. Other members are ignored.
func (r *UtilMcpRpcRequest) UnmarshalJSON(data []byte) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}
	if members == nil {
		return errors.New("invalid type: null, expected struct UtilMcpRpcRequest")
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
	*r = UtilMcpRpcRequest{Tool: name, Arguments: arguments}
	return nil
}

// UtilMcpRpcResponse is the worker's answer to one tool call.
type UtilMcpRpcResponse struct {
	Ok     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *string         `json:"error,omitempty"`
}
