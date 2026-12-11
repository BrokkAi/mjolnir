// Port of mj-cli/tests/mcp.rs.

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func mcp(t testing.TB, root string, args ...string) core.ProcessOutput {
	t.Helper()
	command := mjCommand(t, args...)
	ownTestDaemons(command)
	setEnv(command, "MJ_CONFIG_DIR", filepath.Join(root, "config"))
	setEnv(command, "MJ_DATA_DIR", filepath.Join(root, "data"))
	unsetEnv(command, "MJ_INSTANCE")
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

func TestConfiguredMcpServersRoundTripThroughTheCli(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	output := mcp(t, root, "mcp", "add", "context7", "--env", "CONTEXT7_API_KEY=literal", "--env-from-secret", "CONTEXT7_SECRET",
		"--", "npx", "-y", "@upstash/context7-mcp")
	if !output.Status.Success() {
		t.Fatal(string(output.Stderr))
	}

	output = mcp(t, root, "mcp", "list", "--json")
	if !output.Status.Success() {
		t.Fatal(string(output.Stderr))
	}
	var servers any
	if err := json.Unmarshal(output.Stdout, &servers); err != nil {
		t.Fatal(err)
	}
	expected := []any{map[string]any{
		"name":    "context7",
		"command": "npx",
		"args":    []any{"-y", "@upstash/context7-mcp"},
		"env":     []any{"CONTEXT7_API_KEY", "CONTEXT7_SECRET"},
	}}
	if !reflect.DeepEqual(servers, expected) {
		t.Fatalf("servers = %v, want %v", servers, expected)
	}

	body, err := os.ReadFile(filepath.Join(root, "config/config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	written := string(body)
	if !strings.Contains(written, `from_secret = "CONTEXT7_SECRET"`) {
		t.Fatal(written)
	}
	if !strings.Contains(written, "literal") {
		t.Fatal(written)
	}

	output = mcp(t, root, "mcp", "remove", "context7")
	if !output.Status.Success() {
		t.Fatal(string(output.Stderr))
	}
	output = mcp(t, root, "mcp", "list")
	if !strings.Contains(string(output.Stdout), "no configured MCP servers") {
		t.Fatal(string(output.Stdout))
	}

	output = mcp(t, root, "mcp", "add", "mj-agents", "--", "false")
	if output.Status.Success() {
		t.Fatal("adding the reserved mj-agents server succeeded")
	}
	if !strings.Contains(string(output.Stderr), "reserved by Mjolnir") {
		t.Fatal(string(output.Stderr))
	}
}
