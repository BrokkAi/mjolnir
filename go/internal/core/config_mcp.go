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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// ReservedMcpServerNames are the names Mjolnir's own servers use. A
// configured server may not take one, because two servers with the same name
// would collide in every harness. LegacyClaudeMCPServer stays reserved while
// launches clean up old entries.
var ReservedMcpServerNames = [5]string{
	SubagentMCPServer,
	ReviewMCPServer,
	UtilMCPServer,
	LegacyClaudeMCPServer,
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

// UnmarshalJSON reads the members by their exact names, as serde's derive
// does (encoding/json would match `SERVERS` too): servers defaults to none
// and members it does not know are ignored.
func (c *McpConfig) UnmarshalJSON(data []byte) error {
	members, err := mcpObjectMembers(data, "McpConfig", []string{"servers"})
	if err != nil {
		return err
	}
	var value McpConfig
	if raw, ok := members["servers"]; ok {
		if mcpIsNull(raw) {
			return errors.New("invalid type: null, expected a map")
		}
		if err := json.Unmarshal(raw, &value.Servers); err != nil {
			return err
		}
	}
	*c = value
	return nil
}

// Validate refuses a name or command that would make the server unusable or
// that would collide with one of Mjolnir's own servers.
func (c McpConfig) Validate() error {
	for _, name := range sortedKeys(c.Servers) {
		if err := validateMcpServerName(name); err != nil {
			return err
		}
		if c.Servers[name].Command == "" {
			return l10n.NewError("mcp server %s needs a non-empty command", debugString(name))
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
		if err := server.Env.EnsureResolved(SshHostOsPosix); err != nil {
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

// UnmarshalJSON reads every member as optional (serde default), by its exact
// name as serde's derive does (encoding/json would match `Command` and
// `ARGS` too), and ignores members it does not know.
func (s *McpServerConfig) UnmarshalJSON(data []byte) error {
	members, err := mcpObjectMembers(data, "McpServerConfig", []string{"command", "args", "env"})
	if err != nil {
		return err
	}
	var value McpServerConfig
	if raw, ok := members["command"]; ok {
		if mcpIsNull(raw) {
			return errors.New("invalid type: null, expected path string")
		}
		if err := json.Unmarshal(raw, &value.Command); err != nil {
			return err
		}
	}
	if raw, ok := members["args"]; ok {
		if mcpIsNull(raw) {
			return errors.New("invalid type: null, expected a sequence")
		}
		if err := json.Unmarshal(raw, &value.Args); err != nil {
			return err
		}
	}
	if raw, ok := members["env"]; ok {
		if mcpIsNull(raw) {
			return errors.New("invalid type: null, expected a map")
		}
		if err := json.Unmarshal(raw, &value.Env); err != nil {
			return err
		}
	}
	*s = value
	return nil
}

// mcpObjectMembers reads the members of a JSON object by exact name, failing
// on a repeated known one as serde's derive does; any other JSON value is
// serde's "invalid type" for the struct name.
func mcpObjectMembers(data []byte, name string, known []string) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		unexpected := serdeUnexpected(trimmed)
		if mcpIsNull(trimmed) {
			unexpected = "null"
		}
		return nil, fmt.Errorf("invalid type: %s, expected struct %s", unexpected, name)
	}
	return serdeObjectMembers(data, known)
}

func mcpIsNull(data []byte) bool { return string(bytes.TrimSpace(data)) == "null" }

func (s McpServerConfig) toLaunch(name string) ReviewMcpServer {
	env := map[string]string{}
	// The names as written: the server's host is not known here.
	for key, value := range s.Env.Resolved(SshHostOsPosix) {
		env[key] = value
	}
	return ReviewMcpServer{Name: name, Command: s.Command, Args: slices.Clone(s.Args), Env: env}
}

func validateMcpServerName(name string) error {
	if name == "" {
		return l10n.NewError("an MCP server needs a name")
	}
	if len(name) > 64 {
		return l10n.NewError("mcp server name %s is longer than 64 bytes", debugString(name))
	}
	for i := 0; i < len(name); i++ {
		byteValue := name[i]
		if !(byteValue >= 'a' && byteValue <= 'z' || byteValue >= 'A' && byteValue <= 'Z' ||
			byteValue >= '0' && byteValue <= '9' || byteValue == '-' || byteValue == '_') {
			return l10n.NewError("mcp server %s may only use ASCII letters, digits, '-', and '_'", debugString(name))
		}
	}
	if slices.Contains(ReservedMcpServerNames[:], name) {
		return l10n.NewError("mcp server name %s is reserved by Mjolnir", debugString(name))
	}
	return nil
}
