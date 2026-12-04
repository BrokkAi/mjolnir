// Port of mj-core/src/config/mcp.rs.
//
// The `[mcp]` section: MCP servers every new session receives.
//
// A configured server is a stdio MCP server the person added to Mjolnir
// rather than to one harness profile. It reaches Claude and Kimi through
// their staged profile files and every other harness over ACP; the delivery
// decision lives in ReviewMcpDelivery.

package core

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
)

// ReservedMcpServerNames are the names Mjolnir's own servers use. A
// configured server may not take one, because two servers with the same name
// would collide in every harness.
var ReservedMcpServerNames = [4]string{
	SubagentMCPServer,
	ReviewMCPServer,
	ClaudeMCPServer,
	MemoryMcpServer,
}

// McpConfig is the `[mcp]` section.
type McpConfig struct {
	// Servers are keyed by the name each harness namespaces its tools under.
	Servers map[string]McpServerConfig `json:"servers,omitempty" toml:"servers,omitempty"`
}

func (c McpConfig) IsEmpty() bool { return len(c.Servers) == 0 }

func (c McpConfig) MarshalJSON() ([]byte, error) {
	var object serdeObject
	object.fieldUnless(len(c.Servers) == 0, "servers", c.Servers)
	return object.finish()
}

// Validate refuses a name or command that would make the server unusable or
// that would collide with one of Mjolnir's own servers.
func (c McpConfig) Validate() error {
	for _, name := range sortedKeys(c.Servers) {
		if err := validateMcpServerName(name); err != nil {
			return err
		}
		if c.Servers[name].Command == "" {
			return fmt.Errorf("mcp server %s needs a non-empty command", debugString(name))
		}
	}
	return nil
}

// LaunchServers is the servers as a worker launch carries them, in name
// order.
//
// An environment reference that did not resolve is left out of the values
// and logged. A missing secret must not stop the session from starting: the
// harness starts the server it can.
func (c McpConfig) LaunchServers() []ReviewMcpServer {
	names := sortedKeys(c.Servers)
	servers := make([]ReviewMcpServer, 0, len(names))
	for _, name := range names {
		server := c.Servers[name]
		if err := server.Env.EnsureResolved(); err != nil {
			slog.Warn("MCP server environment did not resolve; starting it without those variables",
				"server", name, "error", err.Error())
		}
		servers = append(servers, server.toLaunch(name))
	}
	return servers
}

// McpServerConfig is one configured stdio MCP server.
type McpServerConfig struct {
	// Command is the executable name or absolute path the harness runs.
	Command string   `json:"command" toml:"command"`
	Args    []string `json:"args,omitempty" toml:"args,omitempty"`
	// Env are the environment values, which may name a secret or an
	// inherited variable.
	Env Environment `json:"env,omitempty" toml:"env,omitempty"`
}

func (s McpServerConfig) MarshalJSON() ([]byte, error) {
	var object serdeObject
	object.field("command", s.Command)
	object.fieldUnless(len(s.Args) == 0, "args", s.Args)
	object.fieldUnless(s.Env.IsEmpty(), "env", s.Env)
	return object.finish()
}

// UnmarshalJSON reads every member as optional (serde default) and ignores
// members it does not know.
func (s *McpServerConfig) UnmarshalJSON(data []byte) error {
	type plain McpServerConfig
	var value plain
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*s = McpServerConfig(value)
	return nil
}

func (s McpServerConfig) toLaunch(name string) ReviewMcpServer {
	env := map[string]string{}
	for key, value := range s.Env.Resolved() {
		env[key] = value
	}
	return ReviewMcpServer{Name: name, Command: s.Command, Args: slices.Clone(s.Args), Env: env}
}

func validateMcpServerName(name string) error {
	if name == "" {
		return fmt.Errorf("an MCP server needs a name")
	}
	if len(name) > 64 {
		return fmt.Errorf("mcp server name %s is longer than 64 bytes", debugString(name))
	}
	for i := 0; i < len(name); i++ {
		byteValue := name[i]
		if !(byteValue >= 'a' && byteValue <= 'z' || byteValue >= 'A' && byteValue <= 'Z' ||
			byteValue >= '0' && byteValue <= '9' || byteValue == '-' || byteValue == '_') {
			return fmt.Errorf("mcp server %s may only use ASCII letters, digits, '-', and '_'", debugString(name))
		}
	}
	if slices.Contains(ReservedMcpServerNames[:], name) {
		return fmt.Errorf("mcp server name %s is reserved by Mjolnir", debugString(name))
	}
	return nil
}
